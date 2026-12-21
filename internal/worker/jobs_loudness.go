package worker

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/analyzer"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

// RunLoudness scans tracks for the compact loudness data used by the picker's
// cue calculation and gain. It is a one-time pass per track (and once per scan
// version); station policies are applied later without touching audio.
func RunLoudness(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	if log == nil {
		log = func(string) {}
	}
	if !cues.Available() {
		return map[string]any{"tracks": 0, "note": "ffmpeg is not available; loudness scans skipped"}, nil
	}
	featureStore, err := features.Connect("", true, false)
	if err != nil || featureStore == nil {
		return map[string]any{"tracks": 0, "note": "could not open the feature store"}, nil
	}
	defer featureStore.Close()
	rows, err := features.LoudnessTodo(conn, featureStore, config.AnalysisSlice, cues.LoudnessVersion)
	if err != nil {
		return nil, err
	}
	total := len(rows)
	if err := jobs.Progress(conn, jobID, 0, total); err != nil {
		log("loudness: progress: " + err.Error())
	}
	if total == 0 {
		return map[string]any{"tracks": 0, "failed": 0, "remaining": 0}, nil
	}
	type task struct {
		ID     string
		Suffix string
	}
	tasks := make([]task, len(rows))
	for i, r := range rows {
		tasks[i] = task{ID: r.ID, Suffix: r.Suffix}
	}
	workers := config.AnalysisWorkers
	if workers < 1 {
		workers = 1
	}
	if workers > total {
		workers = total
	}
	var (
		wg          sync.WaitGroup
		storeMu     sync.Mutex
		progressMu  sync.Mutex
		progressLog sync.Once
		firstErr    string
		failed      int
		done        int
		completed   int
	)
	taskCh := make(chan task)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range taskCh {
				err := loudnessOne(ctx, featureStore, &storeMu, t.ID, t.Suffix)
				progressMu.Lock()
				if err != nil {
					failed++
					if firstErr == "" {
						firstErr = t.ID + ": " + err.Error()
					}
				} else {
					done++
				}
				completed++
				progress := completed
				progressMu.Unlock()

				if err != nil {
					msg := err.Error()
					log("loudness: " + t.ID + ": " + msg)
					// A broken download or unreadable file would otherwise keep
					// coming back in every slice. Record it like a silent track's
					// analysis skip; a new LoudnessVersion retries it.
					if ctx.Err() == nil {
						storeMu.Lock()
						saveErr := features.SaveSkip(featureStore, t.ID, msg, cues.LoudnessVersion)
						storeMu.Unlock()
						if saveErr != nil {
							log("loudness: " + t.ID + ": save skip: " + saveErr.Error())
						}
					}
				}
				if err := jobs.Progress(conn, jobID, progress, total); err != nil {
					progressLog.Do(func() { log("loudness: progress: " + err.Error()) })
				}
			}
		}()
	}
	for _, t := range tasks {
		select {
		case taskCh <- t:
		case <-ctx.Done():
			goto doneTasks
		}
	}
doneTasks:
	close(taskCh)
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	remaining, todoErr := features.LoudnessTodo(conn, featureStore, -1, cues.LoudnessVersion)
	if todoErr != nil {
		return nil, todoErr
	}
	if len(remaining) == 0 {
		stations, stationErr := config.LoadStations("")
		if stationErr != nil {
			log("loudness: could not load stations: " + stationErr.Error())
		} else if _, err := pool.WritePools(conn, stations, log); err != nil {
			return nil, err
		}
	}
	if done == 0 && failed > 0 && len(remaining) == 0 {
		detail := firstErr
		if detail == "" {
			detail = "unknown error"
		}
		return nil, fmt.Errorf("no track loudness could be scanned (%d failed): %s", failed, detail)
	}
	return map[string]any{
		"tracks": done, "failed": failed, "remaining": len(remaining),
	}, nil
}

func loudnessOne(ctx context.Context, featureStore *sql.DB, storeMu *sync.Mutex, trackID, suffix string) error {
	return runTask(func() error {
		tmp, err := os.MkdirTemp("", "spica-loudness-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		name := "track"
		if suffix != "" {
			name = "track." + suffix
		}
		path := filepath.Join(tmp, name)
		if _, err := subsonic.Download(ctx, trackID, path); err != nil {
			return err
		}
		prepared, err := analyzer.PrepareAudio(path, suffix)
		if err != nil {
			return err
		}
		md5, err := analyzer.FileMD5(prepared)
		if err != nil {
			return err
		}
		scan, err := cues.Extract(ctx, prepared)
		if err != nil {
			return err
		}
		storeMu.Lock()
		defer storeMu.Unlock()
		return store.InsertLoudness(featureStore,
			cues.ToRow(trackID, md5, scan, time.Now().Unix()))
	})
}

func missingLoudnessCount(conn, featureStore *sql.DB) (int, error) {
	rows, err := features.LoudnessTodo(conn, featureStore, -1, cues.LoudnessVersion)
	if err != nil {
		return 0, err
	}
	return len(rows), nil
}

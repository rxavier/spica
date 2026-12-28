package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/analyzer"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

var (
	errLoudnessDownload = errors.New("loudness download")
	errLoudnessTemp     = errors.New("loudness temp file")
	errLoudnessStore    = errors.New("loudness store write")
)

func permanentLoudnessError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, cues.ErrNoFFmpeg) || errors.Is(err, errLoudnessStore) || errors.Is(err, errLoudnessTemp) {
		return false
	}
	if errors.Is(err, errLoudnessDownload) {
		var httpErr *subsonic.HTTPError
		return errors.As(err, &httpErr) && (httpErr.StatusCode == 404 || httpErr.StatusCode == 410)
	}
	return true
}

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
	if err != nil {
		return nil, fmt.Errorf("open feature store: %w", err)
	}
	if featureStore == nil {
		return nil, errors.New("open feature store: unavailable")
	}
	defer featureStore.Close()
	rows, err := features.LoudnessTodo(conn, featureStore, config.AnalysisSlice, cues.LoudnessVersion)
	if err != nil {
		return nil, err
	}
	total := len(rows)
	reporter := newProgressReporter(conn, jobID, total, log)
	reporter.report(0)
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
		wg         sync.WaitGroup
		storeMu    sync.Mutex
		progressMu sync.Mutex
		firstErr   string
		failed     int
		skipped    int
		done       int
		completed  int
	)
	taskCh := make(chan task)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range taskCh {
				err := loudnessOne(ctx, featureStore, &storeMu, t.ID, t.Suffix)
				permanent := permanentLoudnessError(ctx, err)
				progressMu.Lock()
				if err != nil {
					if permanent {
						skipped++
					} else {
						failed++
					}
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
					// Permanent per-track failures (missing/unsupported audio) are
					// recorded as skips so they do not come back in every slice;
					// transient download/store/ffmpeg failures stay retryable.
					if permanent && ctx.Err() == nil {
						storeMu.Lock()
						saveErr := features.SaveSkip(featureStore, t.ID, msg, cues.LoudnessVersion)
						storeMu.Unlock()
						if saveErr != nil {
							log("loudness: " + t.ID + ": save skip: " + saveErr.Error())
						}
					}
				}
				reporter.report(progress)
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
	if failed > 0 {
		detail := firstErr
		if detail == "" {
			detail = "unknown error"
		}
		return nil, fmt.Errorf("%d track(s) failed: %s", failed, detail)
	}
	if done == 0 && skipped > 0 && len(remaining) == 0 {
		detail := firstErr
		if detail == "" {
			detail = "unknown error"
		}
		return nil, fmt.Errorf("no track loudness could be scanned (%d skipped): %s", skipped, detail)
	}
	return map[string]any{
		"tracks": done, "failed": failed, "skipped": skipped, "remaining": len(remaining),
	}, nil
}

func loudnessOne(ctx context.Context, featureStore *sql.DB, storeMu *sync.Mutex, trackID, suffix string) error {
	return runTask(func() error {
		tmp, err := os.MkdirTemp("", "spica-loudness-*")
		if err != nil {
			return fmt.Errorf("%w: %v", errLoudnessTemp, err)
		}
		defer os.RemoveAll(tmp)
		suffix = config.SafeSuffix(suffix)
		name := "track"
		if suffix != "" {
			name = "track." + suffix
		}
		path := filepath.Join(tmp, name)
		if _, err := subsonic.Download(ctx, trackID, path); err != nil {
			return fmt.Errorf("%w: %w", errLoudnessDownload, err)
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
		if err := store.InsertLoudness(featureStore,
			cues.ToRow(trackID, md5, scan, time.Now().Unix())); err != nil {
			return fmt.Errorf("%w: %w", errLoudnessStore, err)
		}
		return nil
	})
}

func missingLoudnessCount(conn, featureStore *sql.DB) (int, error) {
	rows, err := features.LoudnessTodo(conn, featureStore, -1, cues.LoudnessVersion)
	if err != nil {
		return 0, err
	}
	return len(rows), nil
}

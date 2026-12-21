package worker

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/analyzer"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

// RunLoudness scans tracks for the compact loudness envelopes used by the
// picker's cue calculation and gain. It is a one-time pass per track (and once
// per envelope version); station policies are applied later without touching
// audio.
func RunLoudness(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	if log == nil {
		log = func(string) {}
	}
	if !cues.Available() {
		return map[string]any{"tracks": 0, "note": "ffmpeg is not available; envelopes skipped"}, nil
	}
	featureStore, err := features.Connect("", true, false)
	if err != nil || featureStore == nil {
		return map[string]any{"tracks": 0, "note": "could not open the feature store"}, nil
	}
	defer featureStore.Close()
	rows, err := features.EnvelopeTodo(conn, featureStore, config.AnalysisSlice, cues.EnvelopeVersion)
	if err != nil {
		return nil, err
	}
	total := len(rows)
	_ = jobs.Progress(conn, jobID, 0, total)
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
		errMu      sync.Mutex
		failed     int
		done       int
		errs       []string
		completed  int
	)
	taskCh := make(chan task)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range taskCh {
				err := envelopeOne(ctx, featureStore, &storeMu, t.ID, t.Suffix)
				progressMu.Lock()
				if err != nil {
					failed++
					errMu.Lock()
					errs = append(errs, t.ID+": "+err.Error())
					errMu.Unlock()
					log("loudness: " + t.ID + ": " + err.Error())
				} else {
					done++
				}
				completed++
				_ = jobs.Progress(conn, jobID, completed, total)
				progressMu.Unlock()
			}
		}()
	}
	for _, t := range tasks {
		select {
		case taskCh <- t:
		case <-ctx.Done():
			goto done
		}
	}
done:
	close(taskCh)
	wg.Wait()
	remaining, _ := features.EnvelopeTodo(conn, featureStore, -1, cues.EnvelopeVersion)
	return map[string]any{
		"tracks": done, "failed": failed, "remaining": len(remaining),
	}, nil
}

func envelopeOne(ctx context.Context, featureStore *sql.DB, storeMu *sync.Mutex, trackID, suffix string) error {
	return runTask(func() error {
		tmp, err := os.MkdirTemp("", "spica-envelope-*")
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
		env, err := cues.Extract(ctx, prepared)
		if err != nil {
			return err
		}
		storeMu.Lock()
		defer storeMu.Unlock()
		return store.InsertEnvelope(featureStore,
			cues.ToRow(trackID, "", env, time.Now().Unix()))
	})
}

func envelopeCount(conn, featureStore *sql.DB) int {
	rows, err := features.EnvelopeTodo(conn, featureStore, -1, cues.EnvelopeVersion)
	if err != nil {
		return 0
	}
	return len(rows)
}

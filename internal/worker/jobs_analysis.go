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
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/models"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
	"github.com/rxavier/spica/internal/years"
)

func configureTaggerGlobals(tagger *models.Tagger) {
	features.SelectRows = func(lowlevel []float32, dims []string, vectors []float32, vectorDims []string) ([]float32, error) {
		return tagger.Select(lowlevel, dims, vectors, vectorDims)
	}
}

func scoreRowsWithTagger(tagger *models.Tagger) features.ScoreRows {
	return func(selected [][]float32) ([][9]float32, error) {
		if len(selected) == 0 {
			return nil, nil
		}
		width := len(selected[0])
		mat, err := models.MatrixFromRows(selected)
		if err != nil {
			return nil, err
		}
		if mat.Cols != width {
			return nil, fmt.Errorf("ragged tagger batch")
		}
		out, err := tagger.Score(mat)
		if err != nil {
			return nil, err
		}
		rows := make([][9]float32, out.Rows)
		for i := 0; i < out.Rows; i++ {
			copy(rows[i][:], out.Row(i))
		}
		return rows, nil
	}
}

func tagPending(conn *sql.DB, tagger *models.Tagger, version string, limit int, log func(string)) (int, error) {
	configureTaggerGlobals(tagger)
	return features.EnsureTags(conn, version, limit, log, scoreRowsWithTagger(tagger))
}

func RunReembed(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	_ = ctx
	if log == nil {
		log = func(string) {}
	}
	if !config.Analysis {
		return map[string]any{"updated": 0, "embedded": 0, "note": "audio analysis is off"}, nil
	}
	featureStore, err := features.Connect("", true, false)
	if err != nil || featureStore == nil {
		return map[string]any{"updated": 0, "embedded": 0, "note": "could not open the feature store"}, nil
	}
	defer featureStore.Close()
	_ = jobs.Progress(conn, jobID, 0, 2)
	updated, err := features.SyncYears(conn, featureStore, "")
	if err != nil {
		return nil, err
	}
	rankerDir, err := models.FetchRanker(config.RankerDir, log)
	if err != nil {
		return nil, err
	}
	ranker, err := models.LoadRanker(rankerDir)
	if err != nil {
		return nil, err
	}
	model, err := models.RankerModelID(rankerDir)
	if err != nil {
		return nil, err
	}
	embedded, err := analyzer.EmbedPending(featureStore, ranker, model, config.AnalysisSlice)
	if err != nil {
		return nil, err
	}
	_ = jobs.Progress(conn, jobID, 2, 2)
	remaining, err := features.CountEmbeddingTodo(featureStore, model, "")
	if err != nil {
		return nil, err
	}
	if remaining > 0 {
		log("reembed: " + itoa(remaining) + " track(s) left")
	}
	return map[string]any{"updated": updated, "embedded": embedded, "remaining": remaining}, nil
}

func RunRetag(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	_ = ctx
	if log == nil {
		log = func(string) {}
	}
	if !config.Analysis {
		return map[string]any{"tagged": 0, "note": "audio analysis is off"}, nil
	}
	taggerDir, err := models.FetchTagger(config.TaggerDir, log)
	if err != nil {
		return nil, err
	}
	tagger, err := models.LoadTagger(taggerDir)
	if err != nil {
		return nil, err
	}
	featureStore, err := features.Connect("", true, false)
	if err != nil || featureStore == nil {
		return map[string]any{"tagged": 0, "note": "could not open the feature store"}, nil
	}
	defer featureStore.Close()
	modelID, err := models.TaggerModelID(taggerDir)
	if err != nil {
		return nil, err
	}
	version := features.TagVersion(modelID)
	_ = jobs.Progress(conn, jobID, 0, 2)
	tagged, err := tagPending(featureStore, tagger, version, config.AnalysisSlice, log)
	if err != nil {
		return nil, err
	}
	_ = jobs.Progress(conn, jobID, 1, 2)
	remaining, err := features.PendingTags(featureStore, version)
	if err != nil {
		return nil, err
	}
	if remaining > 0 {
		log("retag: " + itoa(remaining) + " track(s) left")
	}
	_ = jobs.Progress(conn, jobID, 2, 2)
	return map[string]any{"tagged": tagged, "version": version, "remaining": remaining}, nil
}

type analysisTask struct {
	TrackID string
	Year    int
	Suffix  string
}

func RunAnalysis(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	if log == nil {
		log = func(string) {}
	}
	if !config.Analysis {
		return map[string]any{"tracks": 0, "note": "audio analysis is off (set SPICA_ANALYSIS=1)"}, nil
	}
	var binary string
	if config.ExtractorBinary != "" {
		if info, err := os.Stat(config.ExtractorBinary); err != nil || info.IsDir() {
			return nil, &analyzer.ExtractorError{Msg: "SPICA_EXTRACTOR points to " + config.ExtractorBinary + ", which does not exist"}
		}
		binary = config.ExtractorBinary
	} else if !analyzer.Available("", config.BundledExtractor) {
		return map[string]any{"tracks": 0, "note": "no extractor for this platform"}, nil
	} else if info, err := os.Stat(config.BundledExtractor); err == nil && !info.IsDir() {
		binary = config.BundledExtractor
	} else {
		var err error
		binary, err = analyzer.Fetch(config.ExtractorDir, log)
		if err != nil {
			return nil, err
		}
	}
	log("analysis: extractor " + binary)
	rankerDir, err := models.FetchRanker(config.RankerDir, log)
	if err != nil {
		return nil, err
	}
	ranker, err := models.LoadRanker(rankerDir)
	if err != nil {
		return nil, err
	}
	model, err := models.RankerModelID(config.RankerDir)
	if err != nil {
		return nil, err
	}
	taggerDir, err := models.FetchTagger(config.TaggerDir, log)
	if err != nil {
		return nil, err
	}
	tagger, err := models.LoadTagger(taggerDir)
	if err != nil {
		return nil, err
	}
	taggerModelID, err := models.TaggerModelID(taggerDir)
	if err != nil {
		return nil, err
	}
	taggerVersion := features.TagVersion(taggerModelID)

	featureStore, err := features.Connect("", true, false)
	if err != nil || featureStore == nil {
		return map[string]any{"tracks": 0, "note": "could not open the feature store"}, nil
	}
	defer featureStore.Close()
	tagged, err := tagPending(featureStore, tagger, taggerVersion, config.AnalysisSlice, log)
	if err != nil {
		return nil, err
	}
	pending, err := years.PendingTrackIDs(conn)
	if err != nil {
		return nil, err
	}
	rows, err := features.Todo(conn, featureStore, config.AnalysisSlice, "", pending)
	if err != nil {
		return nil, err
	}
	total := len(rows)
	_ = jobs.Progress(conn, jobID, 0, total)
	done, failed, skipped := 0, 0, 0
	var errorsMu sync.Mutex
	errs := make([]string, 0)
	started := time.Now()
	analysis := &analyzer.Analyzer{
		Binary: binary, Ranker: ranker, Tagger: tagger, Model: model,
		TaggerVersion: taggerVersion, Context: ctx,
	}
	if total > 0 {
		tasks := make([]analysisTask, len(rows))
		for i, row := range rows {
			year := row.MbzYear
			if year == 0 {
				year = row.Year
			}
			tasks[i] = analysisTask{TrackID: row.ID, Year: year, Suffix: row.Suffix}
		}
		workers := config.AnalysisWorkers
		if workers < 1 {
			workers = 1
		}
		var wg sync.WaitGroup
		var progressMu sync.Mutex
		completed := 0
		taskCh := make(chan int)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range taskCh {
					task := tasks[idx]
					err := safeAnalyzeOne(ctx, featureStore, analysis, task, log)
					progressMu.Lock()
					if err != nil {
						var silent *analyzer.SilentAudioError
						if errors.As(err, &silent) {
							_ = features.SaveSkip(featureStore, task.TrackID, err.Error(), "")
							skipped++
							log("analysis: " + task.TrackID + ": silent audio, skipped")
						} else {
							failed++
							errorsMu.Lock()
							errs = append(errs, err.Error())
							errorsMu.Unlock()
							log("analysis: " + task.TrackID + ": " + err.Error())
						}
					} else {
						done++
					}
					completed++
					_ = jobs.Progress(conn, jobID, completed, total)
					progressMu.Unlock()
				}
			}()
		}
		for i := range tasks {
			select {
			case taskCh <- i:
			case <-ctx.Done():
				goto tasksDone
			}
		}
	tasksDone:
		close(taskCh)
		wg.Wait()
	}
	embedded, err := analyzer.EmbedPending(featureStore, ranker, model, 0)
	if err != nil {
		return nil, err
	}
	remaining, err := features.Todo(conn, featureStore, -1, "", pending)
	if err != nil {
		return nil, err
	}
	if total > 0 && done == 0 && failed > 0 {
		detail := "no track could be analysed"
		if len(errs) > 0 {
			detail = errs[0]
		}
		return nil, fmt.Errorf("no track could be analysed (%d failed): %s", failed, detail)
	}
	return map[string]any{
		"tracks": done, "failed": failed, "skipped": skipped, "tagged": tagged,
		"embedded": embedded, "remaining": len(remaining), "waiting_for_years": len(pending),
		"seconds": int(time.Since(started).Seconds()),
	}, nil
}

func safeAnalyzeOne(ctx context.Context, featureStore *sql.DB, analysis *analyzer.Analyzer, task analysisTask, log func(string)) error {
	return runTask(func() error { return analyzeOne(ctx, featureStore, analysis, task, log) })
}

// runTask turns a panic in a per-track analysis goroutine into a normal error
// so one malformed track cannot kill the whole worker process.
func runTask(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("analysis panic: %v", r)
		}
	}()
	return fn()
}

func analyzeOne(ctx context.Context, featureStore *sql.DB, analysis *analyzer.Analyzer, task analysisTask, log func(string)) error {
	tmp, err := os.MkdirTemp("", "spica-analysis-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	name := "track"
	if task.Suffix != "" {
		name = "track." + task.Suffix
	}
	path := filepath.Join(tmp, name)
	if _, err := subsonic.Download(ctx, task.TrackID, path); err != nil {
		return err
	}
	prepared, err := analyzer.PrepareAudio(path, task.Suffix)
	if err != nil {
		return err
	}
	feature, err := analysis.Analyze(featureStore,
		analyzer.TrackInfo{ID: task.TrackID, Year: task.Year}, prepared)
	if err != nil {
		return err
	}
	// The loudness scan is cheap to take from the same downloaded file; a
	// failure here must never fail the analysis itself.
	if feature != nil && cues.Available() {
		row, rerr := store.LoudnessRowByTrack(featureStore, task.TrackID)
		need := rerr == nil && (row == nil || row.Version != cues.LoudnessVersion ||
			(feature.MD5 != "" && row.AudioMD5 != feature.MD5))
		if need {
			if scan, eerr := cues.Extract(ctx, prepared); eerr == nil {
				_ = store.InsertLoudness(featureStore,
					cues.ToRow(task.TrackID, feature.MD5, scan, time.Now().Unix()))
			} else if log != nil {
				log("analysis: loudness " + task.TrackID + ": " + eerr.Error())
			}
		}
	}
	return nil
}

package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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
	if log == nil {
		log = func(string) {}
	}
	if !config.Analysis {
		return map[string]any{"updated": 0, "embedded": 0, "note": "audio analysis is off"}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	featureStore, err := features.Connect("", true, false)
	if err != nil || featureStore == nil {
		return map[string]any{"updated": 0, "embedded": 0, "note": "could not open the feature store"}, nil
	}
	defer featureStore.Close()
	reportProgress(conn, jobID, 0, 2, log)
	updated, err := features.SyncYears(conn, featureStore, "")
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rankerDir, err := models.FetchRanker(config.RankerDir, log)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	embedded, err := analyzer.EmbedPending(featureStore, ranker, model, config.AnalysisSlice)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reportProgress(conn, jobID, 2, 2, log)
	remaining, err := features.CountEmbeddingTodo(featureStore, model, "")
	if err != nil {
		return nil, err
	}
	if remaining > 0 {
		log("reembed: " + strconv.Itoa(remaining) + " track(s) left")
	}
	return map[string]any{"updated": updated, "embedded": embedded, "remaining": remaining}, nil
}

func RunRetag(ctx context.Context, conn *sql.DB, jobID int64, log func(string)) (map[string]any, error) {
	if log == nil {
		log = func(string) {}
	}
	if !config.Analysis {
		return map[string]any{"tagged": 0, "note": "audio analysis is off"}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	taggerDir, err := models.FetchTagger(config.TaggerDir, log)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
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
	reportProgress(conn, jobID, 0, 2, log)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tagged, err := tagPending(featureStore, tagger, version, config.AnalysisSlice, log)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reportProgress(conn, jobID, 1, 2, log)
	remaining, err := features.PendingTags(featureStore, version)
	if err != nil {
		return nil, err
	}
	if remaining > 0 {
		log("retag: " + strconv.Itoa(remaining) + " track(s) left")
	}
	reportProgress(conn, jobID, 2, 2, log)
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
	cuesReady := cues.Available()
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
	if err := jobs.Progress(conn, jobID, 0, total); err != nil {
		log("analysis: progress: " + err.Error())
	}
	done, failed, skipped := 0, 0, 0
	firstErr := ""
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
		var (
			wg          sync.WaitGroup
			progressMu  sync.Mutex
			progressLog sync.Once
			completed   int
		)
		taskCh := make(chan int)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range taskCh {
					task := tasks[idx]
					err := safeAnalyzeOne(ctx, featureStore, analysis, task, cuesReady, log)
					var silent *analyzer.SilentAudioError
					isSilent := err != nil && errors.As(err, &silent)
					progressMu.Lock()
					if err != nil {
						if isSilent {
							skipped++
						} else {
							failed++
							if firstErr == "" {
								firstErr = err.Error()
							}
						}
					} else {
						done++
					}
					completed++
					progress := completed
					progressMu.Unlock()

					if isSilent {
						if saveErr := features.SaveSkip(featureStore, task.TrackID, err.Error(), ""); saveErr != nil {
							log("analysis: " + task.TrackID + ": save skip: " + saveErr.Error())
						}
						log("analysis: " + task.TrackID + ": silent audio, skipped")
					} else if err != nil {
						log("analysis: " + task.TrackID + ": " + err.Error())
					}
					if progressErr := jobs.Progress(conn, jobID, progress, total); progressErr != nil {
						progressLog.Do(func() { log("analysis: progress: " + progressErr.Error()) })
					}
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	embedded, err := analyzer.EmbedPending(featureStore, ranker, model, 0)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	remaining, err := features.Todo(conn, featureStore, -1, "", pending)
	if err != nil {
		return nil, err
	}
	if total > 0 && done == 0 && failed > 0 {
		detail := "no track could be analysed"
		if firstErr != "" {
			detail = firstErr
		}
		return nil, fmt.Errorf("no track could be analysed (%d failed): %s", failed, detail)
	}
	return map[string]any{
		"tracks": done, "failed": failed, "skipped": skipped, "tagged": tagged,
		"embedded": embedded, "remaining": len(remaining), "waiting_for_years": len(pending),
		"seconds": int(time.Since(started).Seconds()),
	}, nil
}

func safeAnalyzeOne(ctx context.Context, featureStore *sql.DB, analysis *analyzer.Analyzer, task analysisTask, cuesReady bool, log func(string)) error {
	return runTask(func() error { return analyzeOne(ctx, featureStore, analysis, task, cuesReady, log) })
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

func analyzeOne(ctx context.Context, featureStore *sql.DB, analysis *analyzer.Analyzer, task analysisTask, cuesReady bool, log func(string)) error {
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
	if feature != nil && cuesReady {
		row, rerr := store.LoudnessRowByTrack(featureStore, task.TrackID)
		if rerr != nil {
			if log != nil {
				log("analysis: loudness " + task.TrackID + ": " + rerr.Error())
			}
			return nil
		}
		need := row == nil || row.Version != cues.LoudnessVersion ||
			(feature.MD5 != "" && row.AudioMD5 != feature.MD5)
		if need {
			scan, eerr := cues.Extract(ctx, prepared)
			if eerr != nil {
				if log != nil {
					log("analysis: loudness " + task.TrackID + ": " + eerr.Error())
				}
			} else if ierr := store.InsertLoudness(featureStore,
				cues.ToRow(task.TrackID, feature.MD5, scan, time.Now().Unix())); ierr != nil {
				if log != nil {
					log("analysis: loudness " + task.TrackID + ": " + ierr.Error())
				}
			}
		}
	}
	return nil
}

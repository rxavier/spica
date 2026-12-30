package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/analyzer"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/settings"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

func TestPermanentErrorClassification(t *testing.T) {
	ctx := context.Background()
	download404 := fmt.Errorf("%w: %w", errAnalysisDownload, &subsonic.HTTPError{StatusCode: 404})
	download401 := fmt.Errorf("%w: %w", errAnalysisDownload, &subsonic.HTTPError{StatusCode: 401})
	if !permanentAnalysisError(ctx, download404) || permanentAnalysisError(ctx, download401) {
		t.Fatal("analysis download classification is wrong")
	}
	if !permanentAnalysisError(ctx, &analyzer.ExtractorError{Msg: "bad audio"}) {
		t.Fatal("extractor failure should be a permanent analysis skip")
	}
	if permanentAnalysisError(ctx, fmt.Errorf("sqlite busy")) {
		t.Fatal("plain store error should stay transient")
	}
	if permanentAnalysisError(ctx, fmt.Errorf("%w: disk full", errAnalysisPrepare)) {
		t.Fatal("temporary prepare failure must stay transient")
	}
	if permanentAnalysisError(ctx, &analyzer.ExtractorUnavailableError{Msg: "exec failed"}) {
		t.Fatal("extractor start failure must stay transient")
	}
	loud404 := fmt.Errorf("%w: %w", errLoudnessDownload, &subsonic.HTTPError{StatusCode: 404})
	loud401 := fmt.Errorf("%w: %w", errLoudnessDownload, &subsonic.HTTPError{StatusCode: 401})
	if !permanentLoudnessError(ctx, loud404) || permanentLoudnessError(ctx, loud401) {
		t.Fatal("loudness download classification is wrong")
	}
	if permanentLoudnessError(ctx, fmt.Errorf("%w: busy", errLoudnessStore)) {
		t.Fatal("loudness store write error should stay transient")
	}
	if permanentLoudnessError(ctx, cues.ErrNoFFmpeg) {
		t.Fatal("missing ffmpeg should stay transient/fatal")
	}
	if permanentLoudnessError(ctx, fmt.Errorf("%w: disk full", errLoudnessPrepare)) {
		t.Fatal("temporary loudness prepare failure must stay transient")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if permanentLoudnessError(cancelled, errors.New("killed")) || permanentAnalysisError(cancelled, &analyzer.ExtractorError{Msg: "killed"}) {
		t.Fatal("cancelled work must not become a permanent skip")
	}
}

func TestMainContextRequeuesInterruptedJob(t *testing.T) {
	oldState, oldConfig, oldAnalysis := config.StateDir, config.ConfigDir, config.Analysis
	dir := t.TempDir()
	config.StateDir, config.ConfigDir, config.Analysis = dir, dir, false
	settings.ResetCache()
	t.Cleanup(func() {
		config.StateDir, config.ConfigDir, config.Analysis = oldState, oldConfig, oldAnalysis
		settings.ResetCache()
	})
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.EnsureSchema(conn); err != nil {
		t.Fatal(err)
	}
	jobID, err := jobs.Create(conn, "refresh")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	started := make(chan struct{})
	oldHandler := Handlers["refresh"]
	Handlers["refresh"] = func(ctx context.Context, _ *sql.DB, _ int64, _ func(string)) (map[string]any, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	t.Cleanup(func() { Handlers["refresh"] = oldHandler })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- MainContext(ctx) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("worker did not claim the job")
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("worker exit code = %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop after cancellation")
	}

	check, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	got, err := jobs.Get(check, jobID)
	if err != nil || got == nil {
		t.Fatalf("job = %+v, %v", got, err)
	}
	if got.Status != "queued" || got.StartedAt != nil {
		t.Fatalf("interrupted job = %+v", got)
	}
}

func TestRunReembedFailsOnFeatureStoreOpenError(t *testing.T) {
	oldState, oldAnalysis := config.StateDir, config.Analysis
	config.StateDir = t.TempDir()
	config.Analysis = true
	t.Cleanup(func() {
		config.StateDir, config.Analysis = oldState, oldAnalysis
		settings.ResetCache()
	})
	if err := os.MkdirAll(features.StorePath(), 0o755); err != nil {
		t.Fatal(err)
	}
	conn, err := library.Connect(filepath.Join(config.StateDir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := RunReembed(context.Background(), conn, 1, nil); err == nil ||
		!strings.Contains(err.Error(), "open feature store") {
		t.Fatalf("RunReembed err = %v", err)
	}
}

func TestRunLoudnessTransientFailureIsNotSkipped(t *testing.T) {
	if !cues.Available() {
		t.Skip("ffmpeg is not installed")
	}
	oldState := config.StateDir
	oldAnalysis, oldSlice := config.Analysis, config.AnalysisSlice
	oldWorkers := config.AnalysisWorkers
	t.Cleanup(func() {
		config.StateDir = oldState
		config.Analysis, config.AnalysisSlice = oldAnalysis, oldSlice
		config.AnalysisWorkers = oldWorkers
		subsonic.ResetSalt()
		settings.ResetCache()
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	config.StateDir = t.TempDir()
	settings.ResetCache()
	if err := settings.SetSubsonic(settings.Subsonic{
		URL: srv.URL, Auth: settings.AuthPassword, Username: "u", Password: "p",
	}); err != nil {
		t.Fatal(err)
	}
	config.Analysis, config.AnalysisSlice, config.AnalysisWorkers = true, 100, 1
	subsonic.ResetSalt()
	conn, err := library.Connect(filepath.Join(config.StateDir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "temp", URI: "http://n/rest/stream?id=temp", Duration: 200, FetchedAt: 1},
	}); err != nil {
		t.Fatal(err)
	}
	fs, err := features.Connect("", true, false)
	if err != nil || fs == nil {
		t.Fatal(err)
	}
	if err := store.InsertFeature(fs, store.Feature{
		TrackID: "temp", AudioMD5: "md5", Extractor: "ext", Version: features.FeatureVersion,
		Lowlevel: []byte{1, 2, 3, 4}, Vectors: []byte{1, 2, 3}, Year: 2020, AnalyzedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	fs.Close()
	if _, err := jobs.Create(conn, "loudness"); err != nil {
		t.Fatal(err)
	}
	job, err := jobs.Claim(conn)
	if err != nil || job == nil {
		t.Fatalf("claim: %v %v", job, err)
	}
	if _, err := RunLoudness(context.Background(), conn, job.ID, nil); err == nil ||
		!strings.Contains(err.Error(), "failed") {
		t.Fatalf("RunLoudness err = %v", err)
	}
	fs, err = features.Connect("", false, true)
	if err != nil || fs == nil {
		t.Fatal(err)
	}
	defer fs.Close()
	todo, err := features.LoudnessTodo(conn, fs, -1, cues.LoudnessVersion)
	if err != nil || len(todo) != 1 || todo[0].ID != "temp" {
		t.Fatalf("transient failure should remain todo, got %v, %v", todo, err)
	}
	skips, err := store.SkipIDs(fs, cues.LoudnessVersion)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := skips["temp"]; ok {
		t.Fatalf("transient failure was recorded as a permanent skip: %v", skips)
	}
}

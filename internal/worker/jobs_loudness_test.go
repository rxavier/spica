package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/jobs"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

func TestRunLoudnessSkipsFailuresAndDoesNotRequeue(t *testing.T) {
	if !cues.Available() {
		t.Skip("ffmpeg is not installed")
	}
	oldState, oldURL := config.StateDir, config.NavidromeURL
	oldUser, oldPass := config.NavidromeUser, config.NavidromePass
	oldAnalysis, oldSlice := config.Analysis, config.AnalysisSlice
	oldWorkers := config.AnalysisWorkers
	defer func() {
		config.StateDir, config.NavidromeURL = oldState, oldURL
		config.NavidromeUser, config.NavidromePass = oldUser, oldPass
		config.Analysis, config.AnalysisSlice = oldAnalysis, oldSlice
		config.AnalysisWorkers = oldWorkers
		subsonic.ResetSalt()
	}()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer srv.Close()
	config.StateDir = t.TempDir()
	config.NavidromeURL = srv.URL
	config.NavidromeUser, config.NavidromePass = "u", "p"
	config.Analysis, config.AnalysisSlice, config.AnalysisWorkers = true, 100, 1
	subsonic.ResetSalt()

	conn, err := navidrome.Connect(filepath.Join(config.StateDir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "bad", URI: "http://n/rest/stream?id=bad", Duration: 200, FetchedAt: 1},
	}); err != nil {
		t.Fatal(err)
	}
	fs, err := features.Connect("", true, false)
	if err != nil || fs == nil {
		t.Fatal(err)
	}
	if err := store.InsertFeature(fs, store.Feature{
		TrackID: "bad", AudioMD5: "md5", Extractor: "ext", Version: features.FeatureVersion,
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
		!strings.Contains(err.Error(), "no track loudness could be scanned") {
		t.Fatalf("RunLoudness err = %v", err)
	}
	fs, err = features.Connect("", false, true)
	if err != nil || fs == nil {
		t.Fatal(err)
	}
	defer fs.Close()
	todo, err := features.LoudnessTodo(conn, fs, -1, cues.LoudnessVersion)
	if err != nil || len(todo) != 0 {
		t.Fatalf("failed track should be skipped, todo = %v, %v", todo, err)
	}
	skips, err := store.SkipIDs(fs, cues.LoudnessVersion)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := skips["bad"]; !ok {
		t.Fatalf("missing loudness skip: %v", skips)
	}
}

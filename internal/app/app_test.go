package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/air"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
)

func TestQueueGuardedRotationUsesPoolOrderAndRotationHistory(t *testing.T) {
	dir := t.TempDir()
	oldState, oldConfig, oldAnalysis := config.StateDir, config.ConfigDir, config.Analysis
	config.StateDir = dir
	config.ConfigDir = filepath.Join(dir, "config")
	config.Analysis = false
	defer func() {
		air.LastClear()
		state.Reset()
		config.StateDir, config.ConfigDir, config.Analysis = oldState, oldConfig, oldAnalysis
	}()
	state.Reset()
	air.LastClear()
	if err := os.MkdirAll(config.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.ConfigDir, "stations.json"),
		[]byte(`{"stations":[{"id":"s","name":"S"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	conn, err := state.Conn()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t0", URI: "http://n/rest/stream?id=t0", Title: "Zero", Artist: "Z", AlbumArtist: "Z", AlbumID: "alb-z", Duration: 100},
		{ID: "tA", URI: "http://n/rest/stream?id=tA", Title: "Old A", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a0", Duration: 100},
		{ID: "t1", URI: "http://n/rest/stream?id=t1", Title: "One", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a1", Duration: 100},
		{ID: "t2", URI: "http://n/rest/stream?id=t2", Title: "Two", Artist: "B", AlbumArtist: "B", AlbumID: "alb-b", Duration: 100},
	}); err != nil {
		t.Fatal(err)
	}
	st := &config.Station{ID: "s", Name: "S", StreamSet: []string{"mp3"}}
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.PoolFile(), []byte(
		"http://n/rest/stream?id=t1\nhttp://n/rest/stream?id=t2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.HistoryFile(), []byte(
		`{"t":"2026-01-01T00:00:00Z","id":"tA","title":"Old A","artist":"A","source":"fallback_rotation","why":""}`+"\n"+
			`{"t":"2026-01-01T00:03:00Z","id":"t0","title":"Zero","artist":"Z","source":"fallback_rotation","why":""}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib, err := state.Library()
	if err != nil {
		t.Fatal(err)
	}
	queueGuardedRotation(st, lib, 0)
	if got := queue.QueuedID(st); got != "t2" {
		t.Fatalf("queued rotation = %q, want t2 (t1 blocked by rotation artist guard)", got)
	}
	if picks, err := os.ReadFile(st.PicksFile()); err == nil && len(strings.TrimSpace(string(picks))) > 0 {
		t.Fatalf("rotation wrote pick ledger: %s", picks)
	}
	if last := air.LastGet(st.ID); last["why"] != "Rotation" {
		t.Fatalf("last=%v", last)
	}
}

func TestStaleScriptWarnings(t *testing.T) {
	current := "enable_autocue_metadata()\nmarker = list.assoc.mem(\"liq_handoff\", b.metadata)\ncross(duration=3.0, transition_s, s_s)\n"
	if got := staleScriptWarnings(current); len(got) != 0 {
		t.Fatalf("current script warned: %v", got)
	}
	old := "crossfade(duration=3.0, s)\noutput.dummy(id=\"clock_s\", s)\n"
	got := staleScriptWarnings(old)
	if len(got) != 3 {
		t.Fatalf("old script warnings = %v", got)
	}
	if !strings.Contains(strings.Join(got, "\n"), "autocue") {
		t.Fatalf("missing autocue warning: %v", got)
	}
}

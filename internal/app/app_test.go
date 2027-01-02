package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/air"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/live"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/plays"
	"github.com/rxavier/spica/internal/presence"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/synthetic"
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

func setFakeIcecast(t *testing.T, mounts map[string]int) {
	t.Helper()
	sources := make([]map[string]any, 0, len(mounts))
	for mount, listeners := range mounts {
		sources = append(sources, map[string]any{
			"listenurl": "http://icecast" + mount,
			"listeners": listeners,
			"title":     "Now Playing",
		})
	}
	payload, err := json.Marshal(map[string]any{"icestats": map[string]any{"source": sources}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status-json.xsl" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	old := config.IcecastURL
	config.IcecastURL = srv.URL
	icecast.Reset()
	icecast.Refresh()
	t.Cleanup(func() {
		srv.Close()
		config.IcecastURL = old
		icecast.Reset()
	})
}

func TestRunStationIterationClearsDirectiveOffAirAndOnRotation(t *testing.T) {
	dir := t.TempDir()
	oldState, oldConfig, oldAnalysis := config.StateDir, config.ConfigDir, config.Analysis
	oldTelnet := config.LiqTelnet
	config.StateDir = dir
	config.ConfigDir = filepath.Join(dir, "config")
	config.Analysis = false
	config.LiqTelnet = "bad"
	defer func() {
		air.LastClear()
		state.Reset()
		live.Reset()
		synthetic.Reset()
		presence.Reset()
		plays.ResetObserved()
		quietMu.Lock()
		delete(quietSince, "lifecycle-test/mp3")
		quietMu.Unlock()
		config.StateDir, config.ConfigDir, config.Analysis = oldState, oldConfig, oldAnalysis
		config.LiqTelnet = oldTelnet
	}()
	state.Reset()
	live.Reset()
	synthetic.Reset()
	presence.Reset()
	air.LastClear()
	plays.ResetObserved()
	if err := os.MkdirAll(config.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lib, err := state.Library()
	if err != nil {
		t.Fatal(err)
	}
	st := &config.Station{ID: "lifecycle-test", Name: "Lifecycle", StreamSet: []string{"mp3"}}
	save := func() {
		t.Helper()
		if _, err := directive.Save(st, directive.State{
			Kind: directive.KindEnergy, Direction: directive.DirUp, ReferenceID: "t1", Remaining: 4,
		}); err != nil {
			t.Fatal(err)
		}
	}
	setFakeIcecast(t, map[string]int{"/lifecycle-test.mp3": 0})
	save()
	runStationIteration(st, lib)
	if dir, err := directive.Load(st); err != nil || dir != nil {
		t.Fatalf("directive survived zero-listener iteration: %+v, %v", dir, err)
	}
	setFakeIcecast(t, map[string]int{"/lifecycle-test.mp3": 1})
	save()
	st.AlwaysPickVal = true
	runStationIteration(st, lib)
	if dir, err := directive.Load(st); err != nil || dir != nil {
		t.Fatalf("directive survived rotation fallback: %+v, %v", dir, err)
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

package stationruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/station"
	"github.com/rxavier/spica/internal/store"
)

func setupSelectorFixture(t *testing.T) (*config.Station, func()) {
	t.Helper()
	dir := t.TempDir()
	oldState, oldConfig, oldAnalysis := config.StateDir, config.ConfigDir, config.Analysis
	config.StateDir = dir
	config.ConfigDir = filepath.Join(dir, "config")
	config.Analysis = false
	state.Reset()
	cleanup := func() {
		state.Reset()
		config.StateDir, config.ConfigDir, config.Analysis = oldState, oldConfig, oldAnalysis
	}
	if err := os.MkdirAll(config.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.ConfigDir, "stations.json"),
		[]byte(`{"stations":[{"id":"s","name":"S"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		cleanup()
		t.Fatal(err)
	}
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/rest/stream?id=t1", Title: "One", Artist: "A", AlbumArtist: "A", AlbumID: "alb1", Duration: 100},
		{ID: "t2", URI: "http://n/rest/stream?id=t2", Title: "Two", Artist: "B", AlbumArtist: "B", AlbumID: "alb2", Duration: 120},
	}); err != nil {
		_ = conn.Close()
		cleanup()
		t.Fatal(err)
	}
	_ = conn.Close()
	st := &config.Station{
		ID: "s", Name: "S", StreamSet: []string{"mp3"},
		AlwaysPickVal: true, PickMode: "topk", PickK: 16, PickTemperature: 0.5,
	}
	state.Reset()
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		cleanup()
		t.Fatal(err)
	}
	if err := os.WriteFile(st.PoolFile(), []byte("http://n/rest/stream?id=t1\nhttp://n/rest/stream?id=t2\n"), 0o644); err != nil {
		cleanup()
		t.Fatal(err)
	}
	return st, cleanup
}

func TestPickerSelectorRotationAndPickerPaths(t *testing.T) {
	st, cleanup := setupSelectorFixture(t)
	defer cleanup()
	sel := &PickerSelector{Station: st, Logf: func(string) {}}
	input := station.SelectionInput{
		StationID: "s",
		Plan:      station.SelectionPlan{Authority: station.AuthorityRotation, Effective: station.AuthorityRotation},
		At:        time.Now(),
	}
	rot, err := sel.Select(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if rot.TrackID == "" || rot.URI == "" || rot.Cue.EffectiveDuration != 100*time.Second {
		t.Fatalf("rotation slot = %+v", rot)
	}

	pickerInput := input
	pickerInput.Plan = station.SelectionPlan{Authority: station.AuthorityPicker, Effective: station.AuthorityPicker}
	pick, err := sel.Select(context.Background(), pickerInput)
	if err != nil {
		t.Fatal(err)
	}
	if pick.TrackID == "" || pick.URI == "" || pick.Cue.EffectiveDuration <= 0 {
		t.Fatalf("picker slot = %+v", pick)
	}
	if _, err := os.Stat(st.PicksFile()); err != nil {
		t.Fatalf("pick ledger not written: %v", err)
	}
}

func TestLegacyEventsWriteNowHistoryAndBoundary(t *testing.T) {
	st, cleanup := setupSelectorFixture(t)
	defer cleanup()
	mixer.CloseSession()
	t.Cleanup(mixer.CloseSession)
	events := &LegacyEvents{Station: st, Logf: func(string) {}}
	slot := station.Slot{TrackID: "t1", Origin: station.OriginPicker, Reason: "Ranker"}
	events.SlotStarted(slot, station.Airing{SlotID: "s-1", TrackID: "t1"})
	if tail := mixer.NowTail(st); !strings.Contains(tail, "A - One") {
		t.Fatalf("now tail = %q", tail)
	}
	recent := queue.Recent(st, 1)
	if len(recent) != 1 || recent[0]["id"] != "t1" || recent[0]["source"] != "picker" {
		t.Fatalf("history = %+v", recent)
	}
	events.SlotHeard(slot, station.Airing{SlotID: "s-1", TrackID: "t1", Heard: true})
	recent = queue.Recent(st, 1)
	if len(recent) != 1 || recent[0]["boundary"] != true {
		t.Fatalf("boundary not recorded: %+v", recent)
	}
}

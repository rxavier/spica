package stationruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/air"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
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
	if err := sel.CommitSelection(rot); err != nil {
		t.Fatalf("commit rotation: %v", err)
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
	if err := sel.CommitSelection(pick); err != nil {
		t.Fatalf("commit pick: %v", err)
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
	events.SlotCommitted(slot)
	if got := air.LastGet(st.ID); len(got) == 0 {
		t.Fatalf("last-airing summary not updated: %+v", got)
	}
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
	if len(recent) != 1 || recent[0]["boundary"] == true {
		t.Fatalf("normal attached transition marked boundary: %+v", recent)
	}
	events.SlotHeard(slot, station.Airing{SlotID: "s-1", TrackID: "t1", Heard: true, OffAir: true})
	recent = queue.Recent(st, 1)
	if len(recent) != 1 || recent[0]["boundary"] != true {
		t.Fatalf("join boundary not recorded: %+v", recent)
	}
}

func TestPickerSelectorUsesSnapshotCurrentAndQueuedGuards(t *testing.T) {
	st, cleanup := setupSelectorFixture(t)
	defer cleanup()
	sel := &PickerSelector{Station: st, Logf: func(string) {}}
	snap := station.Snapshot{
		Airings: []station.Airing{{SlotID: "s-1", TrackID: "t1", Origin: station.OriginRotation}},
		Current: &station.Slot{ID: "s-1", TrackID: "t1", Origin: station.OriginRotation},
	}
	for i := 0; i < 15; i++ {
		rotInput := station.SelectionInput{
			StationID: "s",
			Plan:      station.SelectionPlan{Authority: station.AuthorityRotation, Effective: station.AuthorityRotation},
			Snapshot:  snap,
		}
		rot, err := sel.Select(context.Background(), rotInput)
		if err != nil {
			t.Fatal(err)
		}
		if rot.TrackID != "t2" {
			t.Fatalf("rotation picked guarded current %q, want t2", rot.TrackID)
		}
		pickInput := rotInput
		pickInput.Plan = station.SelectionPlan{Authority: station.AuthorityPicker, Effective: station.AuthorityPicker}
		pick, err := sel.Select(context.Background(), pickInput)
		if err != nil {
			t.Fatal(err)
		}
		if pick.TrackID != "t2" {
			t.Fatalf("picker picked guarded current %q, want t2", pick.TrackID)
		}
	}
}

func TestPickerSelectorDefersSideEffectsUntilCommitAndRefunds(t *testing.T) {
	st, cleanup := setupSelectorFixture(t)
	defer cleanup()
	sel := &PickerSelector{Station: st, Logf: func(string) {}}
	input := station.SelectionInput{
		StationID: "s",
		Plan:      station.SelectionPlan{Authority: station.AuthorityPicker, Effective: station.AuthorityPicker},
	}
	slot, err := sel.Select(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.PicksFile()); !os.IsNotExist(err) {
		t.Fatalf("Select wrote pick ledger before commit")
	}
	if err := sel.CommitSelection(slot); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.PicksFile()); err != nil {
		t.Fatalf("CommitSelection did not write pick ledger: %v", err)
	}
	// Displace the committed selection before it starts.
	if err := sel.RefundSelection(slot); err != nil {
		t.Fatal(err)
	}
	recent, err := queue.RecentE(st, 1)
	if err == nil && len(recent) > 0 && recent[len(recent)-1]["id"] == slot.TrackID {
		t.Fatalf("refund left displaced pick in ledger: %+v", recent)
	}
	if data, err := os.ReadFile(st.PicksFile()); err == nil && strings.Contains(string(data), `"id":"`+slot.TrackID+`"`) {
		t.Fatalf("pick ledger still contains displaced selection: %s", data)
	}
}

func TestCueSnapshotZeroDurationFallsBack(t *testing.T) {
	st := &config.Station{ID: "s", CuePreset: "standard"}
	snap := cueSnapshot(st, &model.Track{ID: "t", Duration: 0})
	if snap.EffectiveDuration <= 0 {
		t.Fatalf("zero-duration track got zero effective duration: %+v", snap)
	}
}

func TestPickerSelectorUnusableDirectiveIsNotLabeledDirectiveAndClearsOnCommit(t *testing.T) {
	st, cleanup := setupSelectorFixture(t)
	defer cleanup()
	saved, err := directive.Save(st, directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirUp, ReferenceID: "missing", Remaining: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	sel := &PickerSelector{Station: st, Logf: func(string) {}}
	input := station.SelectionInput{
		StationID: "s",
		Plan: station.SelectionPlan{
			Authority: station.AuthorityPicker, Effective: station.AuthorityPicker,
			DirectiveActive: true, DirectiveGeneration: saved.Generation,
		},
	}
	slot, err := sel.Select(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if !slot.DirectiveUnusable {
		t.Fatalf("unusable directive not reported: %+v", slot)
	}
	if slot.Origin == station.OriginDirective || slot.DirectiveGeneration != 0 {
		t.Fatalf("unusable directive labeled slot as directive: %+v", slot)
	}
	if got, _ := directive.Load(st); got == nil || got.Remaining != 2 {
		t.Fatalf("Select mutated directive before commit: %+v", got)
	}
	if err := sel.CommitSelection(slot); err != nil {
		t.Fatal(err)
	}
	if got, _ := directive.Load(st); got != nil {
		t.Fatalf("unusable directive survived commit: %+v", got)
	}
}

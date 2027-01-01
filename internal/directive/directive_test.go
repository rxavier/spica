package directive

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/rxavier/spica/internal/config"
)

func setupStation(t *testing.T) *config.Station {
	t.Helper()
	old := config.StateDir
	config.StateDir = t.TempDir()
	t.Cleanup(func() { config.StateDir = old })
	return &config.Station{ID: "example", Name: "Example"}
}

func TestSaveLoadAdvanceAndClear(t *testing.T) {
	st := setupStation(t)
	if d, err := Load(st); err != nil || d != nil {
		t.Fatalf("empty load = %+v, %v", d, err)
	}
	saved, err := Save(st, State{
		Kind: KindEnergy, Direction: DirUp, ReferenceID: "ref", Remaining: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if saved.Generation == 0 || saved.Remaining != 4 || saved.Label() != "Energy up" {
		t.Fatalf("saved = %+v", saved)
	}
	loaded, err := Load(st)
	if err != nil || loaded == nil || loaded.Generation != saved.Generation || loaded.Kind != KindEnergy {
		t.Fatalf("loaded = %+v, %v", loaded, err)
	}
	if err := Advance(st, saved.Generation+1, "picked", false); err != nil {
		t.Fatal(err)
	}
	if loaded, _ = Load(st); loaded.Remaining != 4 {
		t.Fatalf("stale advance changed the directive: %+v", loaded)
	}
	if err := Advance(st, saved.Generation, "picked", false); err != nil {
		t.Fatal(err)
	}
	loaded, _ = Load(st)
	if loaded == nil || loaded.Remaining != 3 || loaded.Generation != saved.Generation {
		t.Fatalf("after advance = %+v", loaded)
	}
	if err := Clear(st); err != nil {
		t.Fatal(err)
	}
	if loaded, err = Load(st); err != nil || loaded != nil {
		t.Fatalf("after clear = %+v, %v", loaded, err)
	}
}

func TestConcurrentAdvanceCountsEveryPick(t *testing.T) {
	st := setupStation(t)
	saved, err := Save(st, State{Kind: KindEnergy, Direction: DirUp, ReferenceID: "ref", Remaining: 4})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Advance(st, saved.Generation, "picked", false); err != nil {
				t.Errorf("advance: %v", err)
			}
		}()
	}
	wg.Wait()
	loaded, _ := Load(st)
	if loaded == nil || loaded.Remaining != 2 {
		t.Fatalf("concurrent advance lost a pick: %+v", loaded)
	}
}

func TestStyleAdvanceRecordsAnchorAndOnSkipReanchors(t *testing.T) {
	st := setupStation(t)
	saved, err := Save(st, State{Kind: KindStyle, ReferenceID: "ref", Remaining: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := Advance(st, saved.Generation, "anchor", false); err != nil {
		t.Fatal(err)
	}
	loaded, _ := Load(st)
	if loaded == nil || loaded.AnchorID != "anchor" || loaded.Remaining != 1 {
		t.Fatalf("after style advance = %+v", loaded)
	}
	if !loaded.OnSkip("anchor", "older") || loaded.AnchorID != "" || loaded.ReferenceID != "ref" {
		t.Fatalf("anchor skip = %+v", loaded)
	}
	if !loaded.OnSkip("ref", "older") || loaded.ReferenceID != "older" {
		t.Fatalf("reference skip = %+v", loaded)
	}
	if loaded.OnSkip("other", "older") {
		t.Fatalf("unrelated skip changed state: %+v", loaded)
	}
	loaded.OnSkip("older", "")
	if loaded.Remaining != 0 || loaded.Active() {
		t.Fatalf("last reference skip should end directive: %+v", loaded)
	}
}

func TestStyleAdvanceResetsStaleAnchor(t *testing.T) {
	st := setupStation(t)
	saved, err := Save(st, State{Kind: KindStyle, ReferenceID: "ref", AnchorID: "stale", Remaining: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := Advance(st, saved.Generation, "fresh", true); err != nil {
		t.Fatal(err)
	}
	loaded, _ := Load(st)
	if loaded == nil || loaded.AnchorID != "fresh" || loaded.Remaining != 1 {
		t.Fatalf("reset anchor = %+v", loaded)
	}
}

func TestReanchorOnSkipHonoursGenerationAndClearsUnrelated(t *testing.T) {
	st := setupStation(t)
	saved, err := Save(st, State{Kind: KindStyle, ReferenceID: "ref", AnchorID: "anchor", Remaining: 2})
	if err != nil {
		t.Fatal(err)
	}
	unchanged, err := ReanchorOnSkip(st, "ref", "older", saved.Generation+1)
	if err != nil || unchanged == nil || unchanged.ReferenceID != "ref" {
		t.Fatalf("stale reanchor changed state: %+v, %v", unchanged, err)
	}
	reanchored, err := ReanchorOnSkip(st, "ref", "older", saved.Generation)
	if err != nil || reanchored == nil || reanchored.ReferenceID != "older" || reanchored.Generation != saved.Generation {
		t.Fatalf("reanchored = %+v, %v", reanchored, err)
	}
	cleared, err := ReanchorOnSkip(st, "anchor", "older", reanchored.Generation)
	if err != nil || cleared == nil || cleared.AnchorID != "" {
		t.Fatalf("anchor skip = %+v, %v", cleared, err)
	}
	gone, err := ReanchorOnSkip(st, "older", "", cleared.Generation)
	if err != nil || gone != nil {
		t.Fatalf("empty previous reference should clear: %+v, %v", gone, err)
	}
	if _, err := os.Stat(st.DirectiveFile()); !os.IsNotExist(err) {
		t.Fatalf("directive file survived clear: %v", err)
	}
}

func TestAdvanceTargetContract(t *testing.T) {
	previous := &State{Kind: KindStyle, ReferenceID: "ref", AnchorID: "anchor", Remaining: 4, Generation: 10}
	reanchoredPick := *previous
	reanchoredPick.ReferenceID = "older"
	reanchoredCommitted := reanchoredPick
	if got := AdvanceTarget(previous, &reanchoredPick, &reanchoredCommitted); got != &reanchoredCommitted {
		t.Fatalf("reanchored advance target = %+v", got)
	}
	stale := *previous
	if got := AdvanceTarget(previous, &stale, &stale); got == nil {
		t.Fatal("unchanged directive should advance")
	}
	mismatch := *previous
	mismatch.Generation = 11
	if got := AdvanceTarget(previous, &stale, &mismatch); got != nil {
		t.Fatalf("unexpected generation change accepted: %+v", got)
	}
	otherCommand := stale
	otherCommand.ReferenceID = "different"
	if got := AdvanceTarget(previous, &stale, &otherCommand); got != nil {
		t.Fatalf("unexpected command change accepted: %+v", got)
	}
	if got := AdvanceTarget(nil, nil, previous); got != nil {
		t.Fatalf("nil previous returned %+v", got)
	}
}

func TestAdvanceForAiringChargesEachPickEntryOnce(t *testing.T) {
	st := setupStation(t)
	saved, err := Save(st, State{Kind: KindEnergy, Direction: DirUp, ReferenceID: "ref", Remaining: 3})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(st.PicksFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf(`{"t":"2026-11-24T18:00:00Z","id":"t1","title":"Song","artist":"A","reason":"Energy up","directive_generation":%d}`+"\n", saved.Generation)
	other := `{"t":"2026-11-24T18:01:00Z","id":"t2","title":"Other","artist":"B","reason":"Ranker"}` + "\n"
	if err := os.WriteFile(st.PicksFile(), []byte(line+other), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := AdvanceForAiring(st, "t2", "Other"); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(st); err != nil || got == nil || got.Remaining != 3 {
		t.Fatalf("non-directive pick advanced directive: %+v, %v", got, err)
	}
	if err := AdvanceForAiring(st, "t1", "Song"); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(st); err != nil || got == nil || got.Remaining != 2 {
		t.Fatalf("airing did not advance directive: %+v, %v", got, err)
	}
	f, err := os.OpenFile(st.PicksFile(), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(line); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := AdvanceForAiring(st, "t1", "Song"); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(st); err != nil || got == nil || got.Remaining != 1 {
		t.Fatalf("second pick did not advance directive: %+v, %v", got, err)
	}
}

func TestAdvanceForAiringHonoursStyleResetAndReportsReadErrors(t *testing.T) {
	st := setupStation(t)
	saved, err := Save(st, State{Kind: KindStyle, ReferenceID: "ref", AnchorID: "stale", Remaining: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(st.PicksFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf(`{"t":"2026-11-24T18:00:00Z","id":"fresh","title":"Song","artist":"A","reason":"Style change","directive_generation":%d,"reset_style_anchor":true}`+"\n", saved.Generation)
	if err := os.WriteFile(st.PicksFile(), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := AdvanceForAiring(st, "fresh", "Song"); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(st); err != nil || got == nil || got.AnchorID != "fresh" || got.Remaining != 1 {
		t.Fatalf("style reset airing = %+v, %v", got, err)
	}
	bad := setupStation(t)
	if err := os.MkdirAll(filepath.Dir(bad.PicksFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(bad.PicksFile(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := AdvanceForAiring(bad, "fresh", "Song"); err == nil {
		t.Fatal("AdvanceForAiring swallowed a picks-ledger read error")
	}
}

func TestRestorePreservesDirectiveState(t *testing.T) {
	st := setupStation(t)
	saved, err := Save(st, State{Kind: KindStyle, ReferenceID: "ref", AnchorID: "anchor", Remaining: 3})
	if err != nil {
		t.Fatal(err)
	}
	loaded, _ := Load(st)
	advanced, err := Save(st, State{Kind: KindStyle, ReferenceID: "ref", Remaining: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := Advance(st, advanced.Generation, "x", false); err != nil {
		t.Fatal(err)
	}
	if err := Restore(st, loaded); err != nil {
		t.Fatal(err)
	}
	if got, _ := Load(st); got == nil || got.Generation != saved.Generation || got.Remaining != 3 || got.AnchorID != "anchor" {
		t.Fatalf("restore = %+v", got)
	}
	if err := Restore(st, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(st); err != nil || got != nil {
		t.Fatalf("nil restore = %+v, %v", got, err)
	}
}

func TestInvalidEnergyDirectionIsInactive(t *testing.T) {
	st := setupStation(t)
	if _, err := Save(st, State{Kind: KindEnergy, Direction: "sideways", ReferenceID: "ref", Remaining: 2}); err == nil {
		t.Fatal("saved invalid energy direction")
	}
	bad := State{Kind: KindEnergy, Direction: "", ReferenceID: "ref", Remaining: 2}
	if bad.Active() {
		t.Fatal("invalid direction should not be active")
	}
}

func TestCorruptFileIsRemoved(t *testing.T) {
	st := setupStation(t)
	if err := os.MkdirAll(config.StateDir+"/directives", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.DirectiveFile(), []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if d, err := Load(st); err != nil || d != nil {
		t.Fatalf("corrupt load = %+v, %v", d, err)
	}
	if _, err := os.Stat(st.DirectiveFile()); !os.IsNotExist(err) {
		t.Fatalf("corrupt directive file not removed: %v", err)
	}
}

func TestSaveRejectsInactiveState(t *testing.T) {
	st := setupStation(t)
	if _, err := Save(st, State{Kind: "nope", ReferenceID: "ref", Remaining: 1}); err == nil {
		t.Fatal("invalid directive should be rejected")
	}
}

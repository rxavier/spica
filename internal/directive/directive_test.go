package directive

import (
	"os"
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
	if err := Advance(st, saved.Generation+1, "picked"); err != nil {
		t.Fatal(err)
	}
	if loaded, _ = Load(st); loaded.Remaining != 4 {
		t.Fatalf("stale advance changed the directive: %+v", loaded)
	}
	if err := Advance(st, saved.Generation, "picked"); err != nil {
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
			if err := Advance(st, saved.Generation, "picked"); err != nil {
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
	if err := Advance(st, saved.Generation, "anchor"); err != nil {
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
	if err != nil || reanchored == nil || reanchored.ReferenceID != "older" || reanchored.Generation == saved.Generation {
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

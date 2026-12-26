package picker

import (
	"math"
	"testing"

	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/tags"
)

func vibeTestTags(energy, valence, acoustic, dance float32) []float32 {
	v := make([]float32, len(tags.Targets))
	v[tags.Target["energy"]] = energy
	v[tags.Target["valence"]] = valence
	v[tags.Target["acousticness"]] = acoustic
	v[tags.Target["danceability"]] = dance
	return v
}

func testVibeScale() TransitionScale {
	return TransitionScale{Energy: 0.25, Valence: 0.25, Acousticness: 0.25, Danceability: 0.25, BPM: 0.25}
}

func TestVibeDistanceWeightsAndFoldsBPM(t *testing.T) {
	scale := testVibeScale()
	tagMap := map[string][]float32{
		"a":  vibeTestTags(0.5, 0.5, 0.5, 0.5),
		"b":  vibeTestTags(0.75, 0.5, 0.5, 0.5),
		"c":  vibeTestTags(0.5, 0.5, 0.5, 0.5),
		"bp": vibeTestTags(0.5, 0.5, 0.5, 0.5),
	}
	bpmMap := map[string]float64{"bp": 120, "bp2": 240, "bp3": 140}
	d, ok := VibeDistance("a", "b", tagMap, bpmMap, &scale, nil)
	if !ok {
		t.Fatal("expected comparable tags")
	}
	almost(t, d, 0.4/0.9, 1e-9)

	d, ok = VibeDistance("bp", "bp2", tagMap, bpmMap, &scale, []TransitionAxis{{Name: "bpm", Weight: 1.0}})
	if !ok {
		t.Fatal("expected comparable bpm")
	}
	if d != 0 {
		t.Fatalf("double-time bpm should fold, got %v", d)
	}
	d, ok = VibeDistance("bp", "bp3", tagMap, bpmMap, &scale, []TransitionAxis{{Name: "bpm", Weight: 1.0}})
	if !ok {
		t.Fatal("expected comparable bpm")
	}
	almost(t, d, math.Abs(math.Log2(140.0/120.0))/scale.BPM, 1e-9)

	if _, ok := VibeDistance("a", "missing", tagMap, bpmMap, &scale, nil); ok {
		t.Fatal("track with no tags/bpm must be incomparable")
	}
}

func TestComputeVibeStillDepletesBudget(t *testing.T) {
	scale := testVibeScale()
	tagMap := map[string][]float32{
		"a": vibeTestTags(0.5, 0.5, 0.5, 0.5),
		"b": vibeTestTags(0.5, 0.5, 0.5, 0.5),
	}
	params := VibeParams{Movement: 0.4, Capacity: 2.0, HalfLife: 4, Window: 8}
	still := ComputeVibe([]string{"a", "b", "a", "b", "a", "b"}, tagMap, nil, &scale, params)
	if still.Pressure() <= 0 {
		t.Fatal("still picks should build pressure")
	}
	almost(t, still.Proximity("a"), 1.0, 1e-9)
	pen := still.Penalties([]*model.Track{{ID: "a"}, {ID: "b"}})
	if pen[0] <= 0 || pen[1] <= 0 {
		t.Fatalf("same-vibe candidates should be penalized: %v", pen)
	}

	movingMap := map[string][]float32{
		"a": vibeTestTags(0.0, 0.0, 0.0, 0.0),
		"b": vibeTestTags(1.0, 1.0, 1.0, 1.0),
	}
	moving := ComputeVibe([]string{"a", "b", "a", "b", "a", "b"}, movingMap, nil, &scale, params)
	if moving.Pressure() >= still.Pressure() {
		t.Fatalf("moving picks should fatigue less: moving %v still %v", moving.Pressure(), still.Pressure())
	}
	if moving.Proximity("a") >= still.Proximity("a") {
		t.Fatalf("moving proximity should be lower: moving %v still %v", moving.Proximity("a"), still.Proximity("a"))
	}
}

func TestApplyVibeEscapeFiltersAndHolds(t *testing.T) {
	scale := testVibeScale()
	tagMap := map[string][]float32{
		"near":  vibeTestTags(0.5, 0.5, 0.5, 0.5),
		"far":   vibeTestTags(0.0, 1.0, 0.0, 1.0),
		"still": vibeTestTags(0.5, 0.5, 0.5, 0.5),
	}
	params := VibeParams{Movement: 0.4, Capacity: 0.5, HalfLife: 4, Window: 8}
	picks := []string{"still", "still", "still", "still"}
	snap := ComputeVibe(picks, tagMap, nil, &scale, params)
	if snap.Pressure() < 1 {
		t.Fatalf("expected exhausted budget, got %v", snap.Pressure())
	}
	rows := []*model.Track{{ID: "near"}, {ID: "far"}}
	flags := make([]bool, len(picks))
	out, fired := ApplyVibeEscape(snap, rows, flags, 0)
	if !fired || len(out) != 1 || out[0].ID != "far" {
		t.Fatalf("fired=%v out=%v", fired, out)
	}
	// Holding the escape is reconstructed from the ledger flag on the escape pick.
	heldIDs := append(append([]string{}, picks...), "far")
	holdFlags := append(append([]bool{}, flags...), true)
	holdSnap := ComputeVibe(heldIDs, tagMap, nil, &scale, params)
	out, fired = ApplyVibeEscape(holdSnap, rows, holdFlags, 0)
	if fired || len(out) != 1 || out[0].ID != "far" {
		t.Fatalf("hold fired=%v out=%v", fired, out)
	}
}

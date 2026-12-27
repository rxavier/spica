package picker

import (
	"math"
	"testing"

	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/tags"
)

func styleAnchorTestTags(energy, valence, acoustic, dance float32) []float32 {
	v := make([]float32, len(tags.Targets))
	v[tags.Target["energy"]] = energy
	v[tags.Target["valence"]] = valence
	v[tags.Target["acousticness"]] = acoustic
	v[tags.Target["danceability"]] = dance
	return v
}

func testStyleAnchorScale() TransitionScale {
	return TransitionScale{Energy: 0.25, Valence: 0.25, Acousticness: 0.25, Danceability: 0.25, BPM: 0.25}
}

func TestStyleAnchorDistanceWeightsAndFoldsBPM(t *testing.T) {
	scale := testStyleAnchorScale()
	tagMap := map[string][]float32{
		"a":  styleAnchorTestTags(0.5, 0.5, 0.5, 0.5),
		"b":  styleAnchorTestTags(0.75, 0.5, 0.5, 0.5),
		"c":  styleAnchorTestTags(0.5, 0.5, 0.5, 0.5),
		"bp": styleAnchorTestTags(0.5, 0.5, 0.5, 0.5),
	}
	bpmMap := map[string]float64{"bp": 120, "bp2": 240, "bp3": 140}
	d, ok := StyleAnchorDistance("a", "b", tagMap, bpmMap, &scale, nil)
	if !ok {
		t.Fatal("expected comparable tags")
	}
	almost(t, d, 0.4/0.9, 1e-9)

	d, ok = StyleAnchorDistance("bp", "bp2", tagMap, bpmMap, &scale, []TransitionAxis{{Name: "bpm", Weight: 1.0}})
	if !ok {
		t.Fatal("expected comparable bpm")
	}
	if d != 0 {
		t.Fatalf("double-time bpm should fold, got %v", d)
	}
	d, ok = StyleAnchorDistance("bp", "bp3", tagMap, bpmMap, &scale, []TransitionAxis{{Name: "bpm", Weight: 1.0}})
	if !ok {
		t.Fatal("expected comparable bpm")
	}
	almost(t, d, math.Abs(math.Log2(140.0/120.0))/scale.BPM, 1e-9)

	if _, ok := StyleAnchorDistance("a", "missing", tagMap, bpmMap, &scale, nil); ok {
		t.Fatal("track with no tags/bpm must be incomparable")
	}
}

func TestComputeStyleAnchorStillDepletesBudget(t *testing.T) {
	scale := testStyleAnchorScale()
	tagMap := map[string][]float32{
		"a": styleAnchorTestTags(0.5, 0.5, 0.5, 0.5),
		"b": styleAnchorTestTags(0.5, 0.5, 0.5, 0.5),
	}
	params := StyleAnchorParams{Movement: 0.4, Capacity: 2.0, HalfLife: 4, Window: 8}
	still := ComputeStyleAnchor([]string{"a", "b", "a", "b", "a", "b"}, tagMap, nil, &scale, params)
	if still.Pressure() <= 0 {
		t.Fatal("still picks should build pressure")
	}
	almost(t, still.Proximity("a"), 1.0, 1e-9)
	pen := still.Penalties([]*model.Track{{ID: "a"}, {ID: "b"}})
	if pen[0] <= 0 || pen[1] <= 0 {
		t.Fatalf("anchored candidates should be penalized: %v", pen)
	}

	movingMap := map[string][]float32{
		"a": styleAnchorTestTags(0.0, 0.0, 0.0, 0.0),
		"b": styleAnchorTestTags(1.0, 1.0, 1.0, 1.0),
	}
	moving := ComputeStyleAnchor([]string{"a", "b", "a", "b", "a", "b"}, movingMap, nil, &scale, params)
	if moving.Pressure() >= still.Pressure() {
		t.Fatalf("moving picks should spend less budget: moving %v still %v", moving.Pressure(), still.Pressure())
	}
	if moving.Proximity("a") >= still.Proximity("a") {
		t.Fatalf("moving proximity should be lower: moving %v still %v", moving.Proximity("a"), still.Proximity("a"))
	}
}

func TestStyleAnchorSoftPenaltyWaitsForGrace(t *testing.T) {
	scale := testStyleAnchorScale()
	tagMap := map[string][]float32{
		"a": styleAnchorTestTags(0.5, 0.5, 0.5, 0.5),
		"b": styleAnchorTestTags(0.5, 0.5, 0.5, 0.5),
	}
	params := StyleAnchorParams{Movement: 0.4, Capacity: 6.0, HalfLife: 8, Window: 8, Grace: 0.70}
	rows := []*model.Track{{ID: "a"}, {ID: "b"}}
	short := ComputeStyleAnchor([]string{"a", "b", "a"}, tagMap, nil, &scale, params)
	if short.Pressure() <= 0 {
		t.Fatal("recent picks should spend some budget")
	}
	if pen := short.Penalties(rows); pen[0] != 0 || pen[1] != 0 {
		t.Fatalf("soft penalty should stay off inside the grace budget: %v", pen)
	}
	longer := ComputeStyleAnchor([]string{"a", "b", "a", "b", "a", "b", "a"}, tagMap, nil, &scale, params)
	if longer.Pressure() <= params.Grace {
		t.Fatalf("expected pressure above grace, got %v", longer.Pressure())
	}
	if pen := longer.Penalties(rows); pen[0] <= 0 || pen[1] <= 0 {
		t.Fatalf("anchored candidates should be penalized after the grace budget: %v", pen)
	}
}

func TestStyleAnchorSoftPenaltyBitesAfterGrace(t *testing.T) {
	if got := budgetPenaltyPressure(0.70, 0.70, 0.70); got != 0 {
		t.Fatalf("pressure at grace should not penalize: %v", got)
	}
	linear := (0.85 - 0.70) / (1 - 0.70)
	got := budgetPenaltyPressure(0.85, 0.70, StyleAnchorPowerDefault)
	almost(t, got, math.Sqrt(0.5), 1e-12)
	if got <= linear {
		t.Fatalf("concave curve should bite harder than linear: %v <= %v", got, linear)
	}
	almost(t, budgetPenaltyPressure(0.85, 0.70, 1), linear, 1e-12)
	almost(t, budgetPenaltyPressure(0.85, 0, 0.5), math.Sqrt(0.85), 1e-12)
}

func TestStyleAnchorDefaultGraceAndClamp(t *testing.T) {
	params := (StyleAnchorParams{}).withDefaults()
	if params.Grace != StyleAnchorGraceDefault || params.Power != StyleAnchorPowerDefault {
		t.Fatalf("defaults = grace %v power %v", params.Grace, params.Power)
	}
	params.Grace = 1.5
	if got := params.withDefaults().Grace; got != maxStyleAnchorGrace {
		t.Fatalf("grace clamp = %v, want %v", got, maxStyleAnchorGrace)
	}
}

func TestApplyStyleAnchorEscapeFiltersAndHolds(t *testing.T) {
	scale := testStyleAnchorScale()
	tagMap := map[string][]float32{
		"near":  styleAnchorTestTags(0.5, 0.5, 0.5, 0.5),
		"far":   styleAnchorTestTags(0.0, 1.0, 0.0, 1.0),
		"still": styleAnchorTestTags(0.5, 0.5, 0.5, 0.5),
	}
	params := StyleAnchorParams{Movement: 0.4, Capacity: 0.5, HalfLife: 4, Window: 8}
	picks := []string{"still", "still", "still", "still"}
	snap := ComputeStyleAnchor(picks, tagMap, nil, &scale, params)
	if snap.Pressure() < 1 {
		t.Fatalf("expected exhausted budget, got %v", snap.Pressure())
	}
	rows := []*model.Track{{ID: "near"}, {ID: "far"}}
	flags := make([]bool, len(picks))
	out, fired := ApplyStyleAnchorEscape(snap, rows, flags, 0)
	if !fired || len(out) != 1 || out[0].ID != "far" {
		t.Fatalf("fired=%v out=%v", fired, out)
	}
	// Holding the escape is reconstructed from the ledger flag on the escape pick.
	heldIDs := append(append([]string{}, picks...), "far")
	holdFlags := append(append([]bool{}, flags...), true)
	holdSnap := ComputeStyleAnchor(heldIDs, tagMap, nil, &scale, params)
	out, fired = ApplyStyleAnchorEscape(holdSnap, rows, holdFlags, 0)
	if fired || len(out) != 1 || out[0].ID != "far" {
		t.Fatalf("hold fired=%v out=%v", fired, out)
	}
}

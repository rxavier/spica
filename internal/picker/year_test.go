package picker

import (
	"testing"

	"github.com/rxavier/spica/internal/model"
)

func TestDefaultYearParamsFollowSpan(t *testing.T) {
	cases := []struct {
		span int
		want float64
	}{{0, 10}, {6, 2}, {30, 5}, {60, 10}, {300, 10}}
	for _, tc := range cases {
		got := DefaultYearParams(Shape{Span: tc.span}).Movement
		if got != tc.want {
			t.Fatalf("span %d: movement %v, want %v", tc.span, got, tc.want)
		}
	}
}

func TestComputeYearStillDepletesBudget(t *testing.T) {
	byID := map[string]*model.Track{}
	stillIDs := make([]string, 8)
	for i := range stillIDs {
		id := "same"
		stillIDs[i] = id
		byID[id] = &model.Track{ID: id, Year: 2000}
	}
	params := YearParams{Movement: 10, Capacity: 2, HalfLife: 4, Window: 8}
	still := ComputeYear(stillIDs, byID, params)
	if still.Pressure() < 1 {
		t.Fatalf("still years should exhaust budget, got %v", still.Pressure())
	}
	rows := []*model.Track{{ID: "near", Year: 2001}, {ID: "far", Year: 2030}}
	pen := still.Penalties(rows)
	if pen[0] <= 0 || pen[1] != 0 {
		t.Fatalf("expected near penalized and far free: %v", pen)
	}

	movingIDs := []string{"a", "b", "a", "b", "a", "b", "a", "b"}
	movingByID := map[string]*model.Track{
		"a": {ID: "a", Year: 1970},
		"b": {ID: "b", Year: 2020},
	}
	moving := ComputeYear(movingIDs, movingByID, params)
	if moving.Pressure() >= still.Pressure() {
		t.Fatalf("moving years should fatigue less: moving %v still %v", moving.Pressure(), still.Pressure())
	}
	unknown := ComputeYear([]string{"unknown"}, map[string]*model.Track{},
		YearParams{Movement: 10, Capacity: 2, HalfLife: 4, Window: 8})
	if unknown.Pressure() != 0 {
		t.Fatalf("unknown years must not build fatigue: %v", unknown.Pressure())
	}
}

func TestYearGuardrailHoldExpiresFromLedger(t *testing.T) {
	rows := make([]*model.Track, 20)
	for i := range rows {
		year := 2001
		if i >= 10 {
			year = 2050
		}
		rows[i] = &model.Track{ID: "r" + string(rune('a'+i)), Year: year}
	}
	byID := map[string]*model.Track{}
	ids := make([]string, 0, 5)
	for i := 0; i < 4; i++ {
		id := "h" + string(rune('a'+i))
		ids = append(ids, id)
		byID[id] = &model.Track{ID: id, Year: 2000}
	}
	ids = append(ids, "esc")
	byID["esc"] = &model.Track{ID: "esc", Year: 2050}
	flags := []bool{false, false, false, false, true}
	snap := ComputeYear(ids, byID, YearParams{Movement: 10, Capacity: 1, HalfLife: 4, Window: 8})
	out, fired := ApplyYearEscape(snap, rows, flags, 0)
	if fired || len(out) != 10 {
		t.Fatalf("held escape should filter without firing: fired=%v rows=%d", fired, len(out))
	}
	for _, row := range out {
		if EffectiveYear(row) < 2050 {
			t.Fatalf("held row inside old era: %d", EffectiveYear(row))
		}
	}

	held := append([]string{}, ids...)
	heldFlags := append([]bool{}, flags...)
	for i := 0; i < 4; i++ {
		id := "n" + string(rune('a'+i))
		held = append(held, id)
		heldFlags = append(heldFlags, false)
		byID[id] = &model.Track{ID: id, Year: 2050}
	}
	expired := ComputeYear(held, byID, YearParams{Movement: 10, Capacity: 100, HalfLife: 4, Window: 8})
	out, fired = ApplyYearEscape(expired, rows, heldFlags, 0)
	if fired || len(out) != len(rows) {
		t.Fatalf("expired hold should be inert: fired=%v rows=%d", fired, len(out))
	}
}

func TestFatigueHoldRefsExpiryAndAlignment(t *testing.T) {
	ids := []string{"a", "b", "c", "d", "e", "f"}
	refs, hold := fatigueHoldRefs(ids, []bool{true, false, false, false, false, false}, 3, 4)
	if !hold || len(refs) != 0 {
		// Escape at index 0 has no pre-escape reference window.
		if hold {
			t.Fatalf("unexpected hold refs %v", refs)
		}
	}
	flags := []bool{false, false, true, false, false, false}
	refs, hold = fatigueHoldRefs(ids, flags, 3, 4)
	if !hold || len(refs) != 2 || refs[0] != "a" || refs[1] != "b" {
		t.Fatalf("hold=%v refs=%v", hold, refs)
	}
	// The flag at index 2 is 4 picks old at len 6: outside the hold.
	if _, hold = fatigueHoldRefs(ids, flags, 3, 3); hold {
		t.Fatal("flag outside hold window should be ignored")
	}
	if _, hold = fatigueHoldRefs(ids, flags[:5], 3, 4); hold {
		t.Fatal("misaligned flags must not hold")
	}
}

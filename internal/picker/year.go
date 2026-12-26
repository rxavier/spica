package picker

import (
	"math"

	"github.com/rxavier/spica/internal/model"
)

// YearParams tunes the year-fatigue axis.
type YearParams struct {
	Movement float64
	Capacity float64
	HalfLife float64
	Window   int
}

// DefaultYearParams derives the year movement threshold from the station span.
func DefaultYearParams(shape Shape) YearParams {
	movement := 10.0
	if shape.Span > 0 {
		movement = float64(clamp(pyRound(float64(shape.Span)/6.0), 2, 10))
	}
	return YearParams{
		Movement: movement,
		Capacity: FatigueCapacityDefault,
		HalfLife: FatigueHalfLifeDefault,
		Window:   FatigueWindowDefault,
	}
}

func (p YearParams) withDefaults(shape Shape) YearParams {
	d := DefaultYearParams(shape)
	if p.Movement <= 0 {
		p.Movement = d.Movement
	}
	if p.Capacity <= 0 {
		p.Capacity = d.Capacity
	}
	if p.HalfLife <= 0 {
		p.HalfLife = d.HalfLife
	}
	if p.Window <= 0 {
		p.Window = d.Window
	}
	return p
}

func (p YearParams) fatigueParams() fatigueParams {
	return fatigueParams{
		Movement: p.Movement,
		Capacity: p.Capacity,
		HalfLife: p.HalfLife,
		Window:   p.Window,
	}
}

// YearSnapshot is the ledger-derived year fatigue state for one pick.
type YearSnapshot struct {
	core *fatigueCore[int]
}

// ComputeYear derives the recent year reference and still-year fatigue budget
// from the pick ledger.
func ComputeYear(pickIDs []string, byID map[string]*model.Track, params YearParams) *YearSnapshot {
	pointOf := func(id string) (int, bool) {
		row := byID[id]
		if row == nil {
			return 0, false
		}
		year := EffectiveYear(row)
		if year <= 0 {
			return 0, false
		}
		return year, true
	}
	distance := func(a, b int) (float64, bool) {
		return math.Abs(float64(a - b)), true
	}
	return &YearSnapshot{
		core: newFatigueCore(params.fatigueParams(), pickIDs, distance, pointOf),
	}
}

// Pressure is how depleted the year budget is: 0 fresh, 1 exhausted.
func (s *YearSnapshot) Pressure() float64 {
	if s == nil {
		return 0
	}
	return s.core.pressure()
}

// Proximity is the recency-weighted kernel proximity of a candidate row to the
// recent pick years, in [0, 1].
func (s *YearSnapshot) Proximity(row *model.Track) float64 {
	if s == nil || row == nil {
		return 0
	}
	year := EffectiveYear(row)
	if year <= 0 {
		return 0
	}
	return s.core.proximity(year, true)
}

// Penalties returns the soft year logit costs for candidate rows.
func (s *YearSnapshot) Penalties(rows []*model.Track) []float64 {
	if s == nil {
		return make([]float64, len(rows))
	}
	return fatiguePenalties(s.core, rows, func(row *model.Track) (int, bool) {
		if row == nil {
			return 0, false
		}
		year := EffectiveYear(row)
		if year <= 0 {
			return 0, false
		}
		return year, true
	})
}

func yearOutside(rows []*model.Track, refYears []int, threshold float64, includeUnknown bool) []*model.Track {
	out := make([]*model.Track, 0, len(rows))
	for _, row := range rows {
		year := EffectiveYear(row)
		if year <= 0 {
			if includeUnknown {
				out = append(out, row)
			}
			continue
		}
		known, far := false, true
		for _, ref := range refYears {
			if ref <= 0 {
				continue
			}
			known = true
			if math.Abs(float64(year-ref)) < threshold {
				far = false
				break
			}
		}
		if known && far {
			out = append(out, row)
		}
	}
	return out
}

// ApplyYearEscape enforces the year guardrail when the budget is exhausted and
// holds the escape away from the old years for a few picks. flags marks prior
// picks where the guardrail fired, so the hold survives restarts via the ledger.
func ApplyYearEscape(snap *YearSnapshot, rows []*model.Track, flags []bool, keep int) ([]*model.Track, bool) {
	if snap == nil {
		return rows, false
	}
	outside := func(refs []int, movement float64, includeUnknown bool) []*model.Track {
		return yearOutside(rows, refs, movement, includeUnknown)
	}
	return fatigueGuardrail(snap.core, rows, flags, keep, outside)
}

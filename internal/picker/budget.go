package picker

import (
	"math"

	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/model"
)

const (
	BudgetCapacityDefault = 6.0
	BudgetHalfLifeDefault = 8.0
	BudgetWindowDefault   = 8
	BudgetHoldDefault     = 4
	BudgetMinWeightShare  = 0.25
)

type budgetParams struct {
	Movement float64
	Capacity float64
	HalfLife float64
	Window   int
	// PenaltyGrace is the fraction of capacity that absorbs proximity spending
	// before soft penalties start. Zero means every spent unit penalizes
	// (year budgeting leaves it unset; StyleAnchorParams supplies its default).
	PenaltyGrace float64
	// PenaltyPower bends the active pressure curve. Zero leaves it linear.
	PenaltyPower float64
}

type budgetCore[P any] struct {
	params    budgetParams
	ids       []string
	refIDs    []string
	refPoints []P
	refValid  []bool
	points    []P
	valid     []bool
	spent     float64
	distance  func(a, b P) (float64, bool)
	pointOf   func(id string) (P, bool)
}

func newBudgetCore[P any](params budgetParams, pickIDs []string,
	distance func(a, b P) (float64, bool), pointOf func(id string) (P, bool)) *budgetCore[P] {
	core := &budgetCore[P]{
		params:   params,
		ids:      append([]string(nil), pickIDs...),
		distance: distance,
		pointOf:  pointOf,
	}
	n := len(core.ids)
	core.points = make([]P, n)
	core.valid = make([]bool, n)
	for i, id := range core.ids {
		if pointOf != nil {
			core.points[i], core.valid[i] = pointOf(id)
		}
	}
	if n == 0 {
		return core
	}
	start := n - params.Window
	if start < 0 {
		start = 0
	}
	core.refIDs = append([]string(nil), core.ids[start:]...)
	core.refPoints = make([]P, len(core.refIDs))
	core.refValid = make([]bool, len(core.refIDs))
	for i, id := range core.refIDs {
		if pointOf != nil {
			core.refPoints[i], core.refValid[i] = pointOf(id)
		}
	}
	for i := 0; i < n; i++ {
		if !core.valid[i] {
			continue
		}
		refStart := i - params.Window
		if refStart < 0 {
			refStart = 0
		}
		proxSum, weightSum := 0.0, 0.0
		for j := refStart; j < i; j++ {
			if !core.valid[j] {
				continue
			}
			d, ok := distance(core.points[i], core.points[j])
			if !ok {
				continue
			}
			w := math.Pow(0.5, float64(i-1-j)/params.HalfLife)
			proxSum += w * budgetKernel(d, params.Movement)
			weightSum += w
		}
		if weightSum <= 0 {
			continue
		}
		spend := proxSum / weightSum
		core.spent += math.Pow(0.5, float64(n-1-i)/params.HalfLife) * spend
	}
	return core
}

func (c *budgetCore[P]) pressure() float64 {
	if c == nil {
		return 0
	}
	return budgetPressure(c.spent, c.params.Capacity)
}

func (c *budgetCore[P]) proximity(point P, valid bool) float64 {
	if c == nil || !valid || len(c.refPoints) == 0 {
		return 0
	}
	n := len(c.refPoints)
	proxSum, weightSum := 0.0, 0.0
	for i, ref := range c.refPoints {
		if !c.refValid[i] {
			continue
		}
		d, ok := c.distance(point, ref)
		if !ok {
			continue
		}
		w := math.Pow(0.5, float64(n-1-i)/c.params.HalfLife)
		proxSum += w * budgetKernel(d, c.params.Movement)
		weightSum += w
	}
	if weightSum <= 0 {
		return 0
	}
	return proxSum / weightSum
}

func (c *budgetCore[P]) holdPoints(flags []bool) ([]P, bool) {
	refs, hold := budgetHoldRefs(c.ids, flags, c.params.Window, BudgetHoldDefault)
	if !hold {
		return nil, false
	}
	out := make([]P, 0, len(refs))
	for _, id := range refs {
		if c.pointOf == nil {
			continue
		}
		if p, ok := c.pointOf(id); ok {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func budgetKernel(movement, threshold float64) float64 {
	if threshold <= 0 {
		return 0
	}
	if movement >= threshold {
		return 0
	}
	if movement <= 0 {
		return 1
	}
	return 1 - movement/threshold
}

func budgetPressure(spent, capacity float64) float64 {
	if capacity <= 0 {
		return 0
	}
	return math.Min(1, math.Max(0, spent/capacity))
}

func budgetPenaltyPressure(pressure, grace, power float64) float64 {
	if pressure <= grace {
		return 0
	}
	if grace > 0 {
		pressure = (pressure - grace) / (1 - grace)
	}
	if power > 0 {
		pressure = math.Pow(pressure, power)
	}
	return pressure
}

func budgetPenalty(proximity, pressure float64) float64 {
	if proximity <= 0 || pressure <= 0 {
		return 0
	}
	return Cap * pressure * proximity
}

func pickEscapeFlags(picks []map[string]any, key string) []bool {
	flags := make([]bool, len(picks))
	for i, entry := range picks {
		flags[i] = jsonval.Truthy(entry[key])
	}
	return flags
}

// budgetHoldRefs reconstructs an active guardrail hold from the ledger. flags
// is aligned with ids and marks the picks where the guardrail fired; the hold
// reference is the recent window immediately before the newest escape pick.
func budgetHoldRefs(ids []string, flags []bool, window, hold int) ([]string, bool) {
	if window <= 0 {
		window = BudgetWindowDefault
	}
	if hold <= 0 {
		hold = BudgetHoldDefault
	}
	if len(ids) == 0 || len(flags) != len(ids) {
		return nil, false
	}
	n := len(ids)
	for i := n - 1; i >= 0 && n-1-i < hold; i-- {
		if !flags[i] {
			continue
		}
		start := i - window
		if start < 0 {
			start = 0
		}
		if start >= i {
			return nil, false
		}
		return append([]string(nil), ids[start:i]...), true
	}
	return nil, false
}

func budgetPenalties[P any](core *budgetCore[P], rows []*model.Track, pointOf func(*model.Track) (P, bool)) []float64 {
	penalty := make([]float64, len(rows))
	if core == nil {
		return penalty
	}
	pressure := budgetPenaltyPressure(core.pressure(), core.params.PenaltyGrace, core.params.PenaltyPower)
	if pressure <= 0 {
		return penalty
	}
	for i, row := range rows {
		var point P
		valid := false
		if row != nil && pointOf != nil {
			point, valid = pointOf(row)
		}
		penalty[i] = budgetPenalty(core.proximity(point, valid), pressure)
	}
	return penalty
}

func budgetEscapePool(rows []*model.Track, start float64, keep int,
	outside func(movement float64, includeUnknown bool) []*model.Track) ([]*model.Track, bool) {
	if len(rows) == 0 {
		return nil, false
	}
	if keep <= 0 {
		keep = keepAtLeast(rows)
	}
	thresholds := []float64{start, start * 0.75, start * 0.5, start * 0.25}
	for _, movement := range thresholds {
		out := outside(movement, false)
		if len(out) >= keep {
			return out, true
		}
	}
	last := thresholds[len(thresholds)-1]
	out := outside(last, true)
	if len(out) >= keep {
		return out, true
	}
	return nil, false
}

func budgetGuardrail[P any](core *budgetCore[P], rows []*model.Track, flags []bool, keep int,
	outside func(refs []P, movement float64, includeUnknown bool) []*model.Track) ([]*model.Track, bool) {
	if core == nil || len(rows) == 0 {
		return rows, false
	}
	pool := func(refs []P) ([]*model.Track, bool) {
		if len(refs) == 0 {
			return nil, false
		}
		return budgetEscapePool(rows, core.params.Movement, keep, func(movement float64, includeUnknown bool) []*model.Track {
			return outside(refs, movement, includeUnknown)
		})
	}
	if refs, hold := core.holdPoints(flags); hold {
		if out, ok := pool(refs); ok {
			return out, false
		}
		return rows, false
	}
	if core.pressure() < 1 {
		return rows, false
	}
	refs := make([]P, 0, len(core.refPoints))
	for i, point := range core.refPoints {
		if core.refValid[i] {
			refs = append(refs, point)
		}
	}
	out, ok := pool(refs)
	if !ok {
		return rows, false
	}
	return out, true
}

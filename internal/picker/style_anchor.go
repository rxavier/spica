package picker

import (
	"math"

	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/tags"
)

// StyleAnchorMovementDefault is the station-normalised tag/BPM distance that counts
// as a full move: 0 is the same sound, 1 IQR on every weighted axis averages to 1.
const StyleAnchorMovementDefault = 0.80

// StyleAnchorGraceDefault is the share of the budget that normal movement can
// spend before the soft style-anchoring penalty starts.
const StyleAnchorGraceDefault = 0.70

// StyleAnchorPowerDefault bends the active pressure curve. Values below one
// make the penalty bite soon after the grace budget runs out instead of waiting
// until the budget is nearly exhausted.
const StyleAnchorPowerDefault = 0.50

// maxStyleAnchorGrace keeps grace strictly below 1 so the active curve stays defined.
const maxStyleAnchorGrace = 0.99

// StyleAnchorParams tunes the style-anchoring budget.
type StyleAnchorParams struct {
	Movement float64
	Capacity float64
	HalfLife float64
	Window   int
	Grace    float64
	Power    float64
}

// DefaultStyleAnchorParams returns the default style-anchoring parameters.
func DefaultStyleAnchorParams() StyleAnchorParams {
	return StyleAnchorParams{
		Movement: StyleAnchorMovementDefault,
		Capacity: BudgetCapacityDefault,
		HalfLife: BudgetHalfLifeDefault,
		Window:   BudgetWindowDefault,
		Grace:    StyleAnchorGraceDefault,
		Power:    StyleAnchorPowerDefault,
	}
}

func (p StyleAnchorParams) withDefaults() StyleAnchorParams {
	d := DefaultStyleAnchorParams()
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
	if p.Grace <= 0 {
		p.Grace = d.Grace
	}
	if p.Grace >= 1 {
		p.Grace = maxStyleAnchorGrace
	}
	if p.Power <= 0 {
		p.Power = d.Power
	}
	return p
}

func (p StyleAnchorParams) budgetParams() budgetParams {
	return budgetParams{
		Movement:     p.Movement,
		Capacity:     p.Capacity,
		HalfLife:     p.HalfLife,
		Window:       p.Window,
		PenaltyGrace: p.Grace,
		PenaltyPower: p.Power,
	}
}

func styleAnchorAxisScale(scale TransitionScale, name string) float64 {
	switch name {
	case "energy":
		return scale.Energy
	case "valence":
		return scale.Valence
	case "acousticness":
		return scale.Acousticness
	case "danceability":
		return scale.Danceability
	case "bpm":
		return scale.BPM
	}
	return 0
}

// StyleAnchorDistance is the normalised tag/BPM movement between two tracks. It
// returns ok=false when too few comparable axes are available.
func StyleAnchorDistance(a, b string, tagMap map[string][]float32, bpmMap map[string]float64,
	scale *TransitionScale, axes []TransitionAxis) (float64, bool) {
	if axes == nil {
		axes = TransitionAxes
	}
	sc := scale
	if sc == nil {
		d := DefaultTransitionScale()
		sc = &d
	}
	aTags, aHas := tagMap[a]
	bTags, bHas := tagMap[b]
	weightSum, totalWeight, cost := 0.0, 0.0, 0.0
	for _, axis := range axes {
		if axis.Weight <= 0 {
			continue
		}
		totalWeight += axis.Weight
		if axis.Name == "bpm" {
			ab, bb := bpmMap[a], bpmMap[b]
			if ab <= 0 || bb <= 0 || sc.BPM <= 0 {
				continue
			}
			delta := math.Abs(math.Log2(ab) - math.Log2(bb))
			delta = math.Abs(delta - math.Round(delta))
			cost += axis.Weight * (delta / sc.BPM)
			weightSum += axis.Weight
			continue
		}
		idx, ok := tags.Target[axis.Name]
		if !ok || !aHas || !bHas || idx >= len(aTags) || idx >= len(bTags) {
			continue
		}
		axisScale := styleAnchorAxisScale(*sc, axis.Name)
		if axisScale <= 0 {
			continue
		}
		delta := math.Abs(float64(aTags[idx]) - float64(bTags[idx]))
		cost += axis.Weight * (delta / axisScale)
		weightSum += axis.Weight
	}
	if totalWeight <= 0 || weightSum < BudgetMinWeightShare*totalWeight {
		return 0, false
	}
	return cost / weightSum, true
}

// StyleAnchorSnapshot is the ledger-derived style-anchoring state for one pick.
type StyleAnchorSnapshot struct {
	core   *budgetCore[string]
	tagMap map[string][]float32
	bpmMap map[string]float64
	scale  *TransitionScale
}

// ComputeStyleAnchor derives the recent style reference and the style-anchoring budget
// budget from the pick ledger. Every pick spends kernel proximity to the
// preceding picks, decayed by the half-life.
func ComputeStyleAnchor(pickIDs []string, tagMap map[string][]float32, bpmMap map[string]float64,
	scale *TransitionScale, params StyleAnchorParams) *StyleAnchorSnapshot {
	params = params.withDefaults()
	sc := scale
	if sc == nil {
		d := DefaultTransitionScale()
		sc = &d
	}
	distance := func(a, b string) (float64, bool) {
		return StyleAnchorDistance(a, b, tagMap, bpmMap, sc, nil)
	}
	pointOf := func(id string) (string, bool) {
		if id == "" {
			return "", false
		}
		return id, true
	}
	return &StyleAnchorSnapshot{
		core:   newBudgetCore(params.budgetParams(), pickIDs, distance, pointOf),
		tagMap: tagMap,
		bpmMap: bpmMap,
		scale:  sc,
	}
}

// Pressure is how depleted the style-anchoring budget is: 0 fresh, 1 exhausted.
func (s *StyleAnchorSnapshot) Pressure() float64 {
	if s == nil {
		return 0
	}
	return s.core.pressure()
}

// Proximity is the recency-weighted kernel proximity of a candidate to the
// recent style reference, in [0, 1].
func (s *StyleAnchorSnapshot) Proximity(id string) float64 {
	if s == nil || id == "" {
		return 0
	}
	return s.core.proximity(id, true)
}

// Penalties returns the soft style-anchoring logit costs for candidate rows.
func (s *StyleAnchorSnapshot) Penalties(rows []*model.Track) []float64 {
	if s == nil {
		return make([]float64, len(rows))
	}
	return budgetPenalties(s.core, rows, func(row *model.Track) (string, bool) {
		if row == nil || row.ID == "" {
			return "", false
		}
		return row.ID, true
	})
}

func styleAnchorOutside(rows []*model.Track, refs []string, snap *StyleAnchorSnapshot, movement float64, includeUnknown bool) []*model.Track {
	threshold := movement
	if threshold <= 0 {
		threshold = snap.core.params.Movement
	}
	out := make([]*model.Track, 0, len(rows))
	for _, row := range rows {
		comparable, far := false, true
		for _, ref := range refs {
			d, ok := StyleAnchorDistance(row.ID, ref, snap.tagMap, snap.bpmMap, snap.scale, nil)
			if !ok {
				continue
			}
			comparable = true
			if d < threshold {
				far = false
				break
			}
		}
		if comparable && far {
			out = append(out, row)
		} else if !comparable && includeUnknown {
			out = append(out, row)
		}
	}
	return out
}

// ApplyStyleAnchorEscape enforces the style-anchoring guardrail when the budget is exhausted and
// holds the escape away from the old style for a few picks. flags marks prior
// picks where the guardrail fired, so the hold survives restarts via the ledger.
func ApplyStyleAnchorEscape(snap *StyleAnchorSnapshot, rows []*model.Track, flags []bool, keep int) ([]*model.Track, bool) {
	if snap == nil {
		return rows, false
	}
	outside := func(refs []string, movement float64, includeUnknown bool) []*model.Track {
		return styleAnchorOutside(rows, refs, snap, movement, includeUnknown)
	}
	return budgetGuardrail(snap.core, rows, flags, keep, outside)
}

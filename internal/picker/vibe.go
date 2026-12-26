package picker

import (
	"math"

	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/tags"
)

// VibeMovementDefault is the station-normalised tag/BPM distance that counts
// as a full move: 0 is the same sound, 1 IQR on every weighted axis averages to 1.
const VibeMovementDefault = 0.80

// VibeParams tunes the vibe-fatigue axis.
type VibeParams struct {
	Movement float64
	Capacity float64
	HalfLife float64
	Window   int
}

// DefaultVibeParams returns the default vibe-fatigue parameters.
func DefaultVibeParams() VibeParams {
	return VibeParams{
		Movement: VibeMovementDefault,
		Capacity: FatigueCapacityDefault,
		HalfLife: FatigueHalfLifeDefault,
		Window:   FatigueWindowDefault,
	}
}

func (p VibeParams) withDefaults() VibeParams {
	d := DefaultVibeParams()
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

func (p VibeParams) fatigueParams() fatigueParams {
	return fatigueParams{
		Movement: p.Movement,
		Capacity: p.Capacity,
		HalfLife: p.HalfLife,
		Window:   p.Window,
	}
}

func vibeAxisScale(scale TransitionScale, name string) float64 {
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

// VibeDistance is the normalised tag/BPM movement between two tracks. It
// returns ok=false when too few comparable axes are available.
func VibeDistance(a, b string, tagMap map[string][]float32, bpmMap map[string]float64,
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
		axisScale := vibeAxisScale(*sc, axis.Name)
		if axisScale <= 0 {
			continue
		}
		delta := math.Abs(float64(aTags[idx]) - float64(bTags[idx]))
		cost += axis.Weight * (delta / axisScale)
		weightSum += axis.Weight
	}
	if totalWeight <= 0 || weightSum < FatigueMinWeightShare*totalWeight {
		return 0, false
	}
	return cost / weightSum, true
}

// VibeSnapshot is the ledger-derived fatigue state for one pick.
type VibeSnapshot struct {
	core   *fatigueCore[string]
	tagMap map[string][]float32
	bpmMap map[string]float64
	scale  *TransitionScale
}

// ComputeVibe derives the recent vibe reference and the still-pick fatigue
// budget from the pick ledger. Every pick spends kernel proximity to the
// preceding picks, decayed by the half-life.
func ComputeVibe(pickIDs []string, tagMap map[string][]float32, bpmMap map[string]float64,
	scale *TransitionScale, params VibeParams) *VibeSnapshot {
	params = params.withDefaults()
	sc := scale
	if sc == nil {
		d := DefaultTransitionScale()
		sc = &d
	}
	distance := func(a, b string) (float64, bool) {
		return VibeDistance(a, b, tagMap, bpmMap, sc, nil)
	}
	pointOf := func(id string) (string, bool) {
		if id == "" {
			return "", false
		}
		return id, true
	}
	return &VibeSnapshot{
		core:   newFatigueCore(params.fatigueParams(), pickIDs, distance, pointOf),
		tagMap: tagMap,
		bpmMap: bpmMap,
		scale:  sc,
	}
}

// Pressure is how depleted the vibe budget is: 0 fresh, 1 exhausted.
func (s *VibeSnapshot) Pressure() float64 {
	if s == nil {
		return 0
	}
	return s.core.pressure()
}

// Proximity is the recency-weighted kernel proximity of a candidate to the
// recent vibe reference, in [0, 1].
func (s *VibeSnapshot) Proximity(id string) float64 {
	if s == nil || id == "" {
		return 0
	}
	return s.core.proximity(id, true)
}

// Penalties returns the soft vibe logit costs for candidate rows.
func (s *VibeSnapshot) Penalties(rows []*model.Track) []float64 {
	if s == nil {
		return make([]float64, len(rows))
	}
	return fatiguePenalties(s.core, rows, func(row *model.Track) (string, bool) {
		if row == nil || row.ID == "" {
			return "", false
		}
		return row.ID, true
	})
}

func vibeOutside(rows []*model.Track, refs []string, snap *VibeSnapshot, movement float64, includeUnknown bool) []*model.Track {
	threshold := movement
	if threshold <= 0 {
		threshold = snap.core.params.Movement
	}
	out := make([]*model.Track, 0, len(rows))
	for _, row := range rows {
		comparable, far := false, true
		for _, ref := range refs {
			d, ok := VibeDistance(row.ID, ref, snap.tagMap, snap.bpmMap, snap.scale, nil)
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

// ApplyVibeEscape enforces the vibe guardrail when the budget is exhausted and
// holds the escape away from the old vibe for a few picks. flags marks prior
// picks where the guardrail fired, so the hold survives restarts via the ledger.
func ApplyVibeEscape(snap *VibeSnapshot, rows []*model.Track, flags []bool, keep int) ([]*model.Track, bool) {
	if snap == nil {
		return rows, false
	}
	outside := func(refs []string, movement float64, includeUnknown bool) []*model.Track {
		return vibeOutside(rows, refs, snap, movement, includeUnknown)
	}
	return fatigueGuardrail(snap.core, rows, flags, keep, outside)
}

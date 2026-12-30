package picker

import (
	"math"
	"sort"

	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/tags"
)

const (
	EnergyPercentileJump = 0.20
	StyleTargetQuantile  = 0.75
	StyleTargetCap       = 0.90
	StyleHoldQuantile    = 0.30
)

type directiveOutcome struct {
	Rows        []*model.Track
	Applied     bool
	ResetAnchor bool
	Reason      string
}

func hasEnergyTag(tagMap map[string][]float32, id string) bool {
	vals, ok := tagMap[id]
	idx, hasIdx := tags.Target["energy"]
	return ok && hasIdx && idx < len(vals)
}

func filterExcluded(rows []*model.Track, excluded map[string]bool) []*model.Track {
	if len(excluded) == 0 {
		return rows
	}
	out := make([]*model.Track, 0, len(rows))
	for _, row := range rows {
		if row != nil && !excluded[row.ID] {
			out = append(out, row)
		}
	}
	return out
}

func sortedValues(values []float64) []float64 {
	out := append([]float64(nil), values...)
	sort.Float64s(out)
	return out
}

func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	q = min(1, max(0, q))
	pos := q * float64(len(sorted)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	return sorted[lo] + (sorted[hi]-sorted[lo])*(pos-float64(lo))
}

func percentileRank(sorted []float64, value float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	le := sort.Search(len(sorted), func(i int) bool { return sorted[i] > value })
	lt := sort.Search(len(sorted), func(i int) bool { return sorted[i] >= value })
	return (float64(lt) + float64(le)) / (2 * float64(len(sorted)))
}

func energyValues(rows []*model.Track, tagMap map[string][]float32) []float64 {
	idx, ok := tags.Target["energy"]
	if !ok {
		return nil
	}
	out := make([]float64, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			continue
		}
		vals, ok := tagMap[row.ID]
		if !ok || idx >= len(vals) {
			continue
		}
		out = append(out, float64(vals[idx]))
	}
	return out
}

func energyPool(rows []*model.Track, tagMap map[string][]float32, sorted []float64,
	ref, delta float64, direction string) []*model.Track {
	p := percentileRank(sorted, ref)
	up := direction != directive.DirDown
	target := p + delta
	if !up {
		target = p - delta
	}
	median := quantile(sorted, 0.5)
	threshold := quantile(sorted, target)
	if up {
		threshold = math.Max(threshold, median)
	} else {
		threshold = math.Min(threshold, median)
	}
	idx, ok := tags.Target["energy"]
	if !ok {
		return nil
	}
	out := make([]*model.Track, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			continue
		}
		vals, ok := tagMap[row.ID]
		if !ok || idx >= len(vals) {
			continue
		}
		v := float64(vals[idx])
		if (up && v >= threshold) || (!up && v <= threshold) {
			out = append(out, row)
		}
	}
	return out
}

func cosineDistance(a, b []float32) float64 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var dot, na, nb float64
	for i := 0; i < n; i++ {
		x, y := float64(a[i]), float64(b[i])
		dot += x * y
		na += x * x
		nb += y * y
	}
	if na == 0 || nb == 0 {
		return 1
	}
	return 1 - dot/(math.Sqrt(na)*math.Sqrt(nb))
}

func distanceMap(emb *EmbeddingsView, originID string, stationRows, rows []*model.Track) (map[string]float64, []float64, bool) {
	if emb == nil || !emb.Has(originID) {
		return nil, nil, false
	}
	origin := emb.Vector(originID)
	seen := map[string]bool{}
	dist := map[string]float64{}
	vals := make([]float64, 0, len(rows))
	add := func(row *model.Track) {
		if row == nil || seen[row.ID] || !emb.Has(row.ID) {
			return
		}
		seen[row.ID] = true
		d := cosineDistance(origin, emb.Vector(row.ID))
		dist[row.ID] = d
		if row.ID != originID {
			vals = append(vals, d)
		}
	}
	for _, row := range stationRows {
		add(row)
	}
	for _, row := range rows {
		add(row)
	}
	if len(vals) == 0 {
		return nil, nil, false
	}
	sort.Float64s(vals)
	return dist, vals, true
}

func stylePool(rows []*model.Track, refDist, anchorDist map[string]float64,
	refVals, anchorVals []float64, lowerQ, upperQ, holdQ float64, sticky bool) []*model.Track {
	lower := quantile(refVals, lowerQ)
	upper := quantile(refVals, upperQ)
	var hold float64
	if sticky {
		hold = quantile(anchorVals, holdQ)
	}
	out := make([]*model.Track, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			continue
		}
		d, ok := refDist[row.ID]
		if !ok || d < lower {
			continue
		}
		if sticky {
			da, ok := anchorDist[row.ID]
			if !ok || da > hold {
				continue
			}
		} else if d > upper {
			continue
		}
		out = append(out, row)
	}
	return out
}

func applyDirective(rows, stationRows []*model.Track, emb *EmbeddingsView,
	tagMap map[string][]float32, dir *directive.State) directiveOutcome {
	if dir == nil || !dir.Active() || len(rows) == 0 || len(stationRows) == 0 {
		return directiveOutcome{Rows: rows}
	}
	minPool := keepAtLeast(rows)
	switch dir.Kind {
	case directive.KindEnergy:
		vals := energyValues(stationRows, tagMap)
		if len(vals) == 0 {
			return directiveOutcome{Rows: rows}
		}
		refVals, ok := tagMap[dir.ReferenceID]
		idx, hasIdx := tags.Target["energy"]
		if !ok || !hasIdx || idx >= len(refVals) {
			return directiveOutcome{Rows: rows}
		}
		sorted := sortedValues(vals)
		var last []*model.Track
		for _, factor := range []float64{1, 0.75, 0.5} {
			pool := energyPool(rows, tagMap, sorted, float64(refVals[idx]), EnergyPercentileJump*factor, dir.Direction)
			if len(pool) >= minPool {
				return directiveOutcome{Rows: pool, Applied: true, Reason: dir.Label()}
			}
			if len(pool) > 0 {
				last = pool
			}
		}
		if len(last) > 0 {
			return directiveOutcome{Rows: last, Applied: true, Reason: dir.Label()}
		}
		return directiveOutcome{Rows: rows}
	case directive.KindStyle:
		refDist, refVals, ok := distanceMap(emb, dir.ReferenceID, stationRows, rows)
		if !ok {
			return directiveOutcome{Rows: rows}
		}
		sticky := dir.AnchorID != ""
		resetAnchor := false
		var anchorDist map[string]float64
		var anchorVals []float64
		if sticky {
			anchorDist, anchorVals, ok = distanceMap(emb, dir.AnchorID, stationRows, rows)
			if !ok {
				sticky = false
				resetAnchor = true
			}
		}
		stages := []struct{ lower, upper, hold float64 }{
			{StyleTargetQuantile, StyleTargetCap, StyleHoldQuantile},
			{0.60, 0.95, 0.45},
			{0.45, 1.0, 0.60},
		}
		var last []*model.Track
		for _, stage := range stages {
			pool := stylePool(rows, refDist, anchorDist, refVals, anchorVals,
				stage.lower, stage.upper, stage.hold, sticky)
			if len(pool) >= minPool {
				return directiveOutcome{Rows: pool, Applied: true, ResetAnchor: resetAnchor, Reason: dir.Label()}
			}
			if len(pool) > 0 {
				last = pool
			}
		}
		if len(last) > 0 {
			return directiveOutcome{Rows: last, Applied: true, ResetAnchor: resetAnchor, Reason: dir.Label()}
		}
		return directiveOutcome{Rows: rows}
	}
	return directiveOutcome{Rows: rows}
}

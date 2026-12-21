package picker

import (
	"math"
	"math/rand"
	"sort"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
)

const (
	SeatCandidates  = 4
	SeatTemperature = 1.0
	ContextSize     = 4
)

func argsortDesc(scores []float32) []int {
	idx := make([]int, len(scores))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		return scores[idx[a]] > scores[idx[b]]
	})
	return idx
}

func weightedChoice(rng *rand.Rand, weights []float64) int {
	total := 0.0
	for _, w := range weights {
		total += w
	}
	if total <= 0 {
		return 0
	}
	r := rng.Float64() * total
	acc := 0.0
	for i, w := range weights {
		acc += w
		if r < acc {
			return i
		}
	}
	return len(weights) - 1
}

func seatDraw(scores []float32, indices []int, rng *rand.Rand) int {
	if len(indices) == 1 {
		return indices[0]
	}
	logits := make([]float64, len(indices))
	maxLogit := math.Inf(-1)
	for i, idx := range indices {
		v := float64(scores[idx]) / SeatTemperature
		logits[i] = v
		if v > maxLogit {
			maxLogit = v
		}
	}
	weights := make([]float64, len(indices))
	sum := 0.0
	for i := range logits {
		w := math.Exp(logits[i] - maxLogit)
		weights[i] = w
		sum += w
	}
	for i := range weights {
		weights[i] /= sum
	}
	return indices[weightedChoice(rng, weights)]
}

func DiverseExact(scores []float32, rows []*model.Track, k int, artists []string) []int {
	if artists == nil {
		artists = make([]string, len(rows))
		for i, row := range rows {
			artists[i] = EffectiveArtist(row)
		}
	}
	chosen := make([]int, 0, k)
	rest := make([]int, 0)
	seenArtists := map[string]bool{}
	albums := map[string]bool{}
	for _, index := range argsortDesc(scores) {
		row := rows[index]
		artist := artists[index]
		album := row.AlbumID
		if (artist != "" && seenArtists[artist]) || (album != "" && albums[album]) {
			rest = append(rest, index)
			continue
		}
		if artist != "" {
			seenArtists[artist] = true
		}
		if album != "" {
			albums[album] = true
		}
		chosen = append(chosen, index)
		if len(chosen) >= k {
			break
		}
	}
	if len(chosen) < k {
		need := k - len(chosen)
		if need > len(rest) {
			need = len(rest)
		}
		chosen = append(chosen, rest[:need]...)
	}
	sort.SliceStable(chosen, func(a, b int) bool {
		return scores[chosen[a]] > scores[chosen[b]]
	})
	return chosen
}

func Diverse(scores []float32, rows []*model.Track, k int, rng *rand.Rand, artists []string) []int {
	if rng == nil {
		return DiverseExact(scores, rows, k, artists)
	}
	if artists == nil {
		artists = make([]string, len(rows))
		for i, row := range rows {
			artists[i] = EffectiveArtist(row)
		}
	}
	groupOrder := make([]string, 0)
	groups := map[string][]int{}
	for _, index := range argsortDesc(scores) {
		artist := artists[index]
		key := artist
		if key == "" {
			key = "\x00" + string(rune(index))
		}
		if _, ok := groups[key]; !ok {
			groupOrder = append(groupOrder, key)
		}
		groups[key] = append(groups[key], index)
	}
	seats := make([]int, 0, len(groupOrder))
	for _, key := range groupOrder {
		indices := groups[key]
		if len(indices) > SeatCandidates {
			indices = indices[:SeatCandidates]
		}
		seats = append(seats, seatDraw(scores, indices, rng))
	}
	sort.SliceStable(seats, func(a, b int) bool {
		return scores[seats[a]] > scores[seats[b]]
	})
	chosen := make([]int, 0, k)
	albums := map[string]bool{}
	for _, index := range seats {
		album := rows[index].AlbumID
		if album != "" && albums[album] {
			continue
		}
		if album != "" {
			albums[album] = true
		}
		chosen = append(chosen, index)
		if len(chosen) >= k {
			sort.SliceStable(chosen, func(a, b int) bool {
				return scores[chosen[a]] > scores[chosen[b]]
			})
			return chosen
		}
	}
	taken := map[int]bool{}
	for _, index := range chosen {
		taken[index] = true
	}
	for _, index := range argsortDesc(scores) {
		if taken[index] {
			continue
		}
		chosen = append(chosen, index)
		taken[index] = true
		if len(chosen) >= k {
			break
		}
	}
	sort.SliceStable(chosen, func(a, b int) bool {
		return scores[chosen[a]] > scores[chosen[b]]
	})
	return chosen
}

func TopCandidates(scores []float32, station *config.Station, rows []*model.Track, rng *rand.Rand, artists []string) []int {
	if len(scores) == 1 {
		return []int{0}
	}
	if station.PickMode == "argmax" {
		best := 0
		for i := 1; i < len(scores); i++ {
			if scores[i] > scores[best] {
				best = i
			}
		}
		return []int{best}
	}
	k := station.PickK
	if k < 1 {
		k = 1
	}
	if k > len(scores) {
		k = len(scores)
	}
	if rows == nil {
		order := argsortDesc(scores)
		return order[:k]
	}
	return Diverse(scores, rows, k, rng, artists)
}

func Draw(scores []float32, top []int, station *config.Station, rng *rand.Rand) int {
	return DrawWithMinP(scores, top, station, rng, 0)
}

// DrawWithMinP is Draw with an optional min-p filter applied before sampling.
func DrawWithMinP(scores []float32, top []int, station *config.Station, rng *rand.Rand, minP float64) int {
	if len(top) == 1 {
		return top[0]
	}
	maxScore := scores[top[0]]
	for _, idx := range top[1:] {
		if scores[idx] > maxScore {
			maxScore = scores[idx]
		}
	}
	temp := station.PickTemperature
	if temp < 0.05 {
		temp = 0.05
	}
	weights := make([]float64, len(top))
	for i, idx := range top {
		weights[i] = math.Exp((float64(scores[idx]) - float64(maxScore)) / temp)
	}
	if minP > 0 {
		maxW := 0.0
		for _, w := range weights {
			if w > maxW {
				maxW = w
			}
		}
		filtered := make([]int, 0, len(top))
		for i, idx := range top {
			if weights[i] >= minP*maxW {
				filtered = append(filtered, idx)
			}
		}
		if len(filtered) == 0 {
			return top[0]
		}
		return Draw(scores, filtered, station, rng)
	}
	sum := 0.0
	for _, w := range weights {
		sum += w
	}
	if sum <= 0 {
		return top[0]
	}
	for i := range weights {
		weights[i] /= sum
	}
	return top[weightedChoice(rng, weights)]
}

func ArtistRank(scores []float32, rows []*model.Track, index int, artists []string) *int {
	if artists == nil {
		artists = make([]string, len(rows))
		for i, row := range rows {
			artists[i] = EffectiveArtist(row)
		}
	}
	artist := artists[index]
	if artist == "" {
		return nil
	}
	mine := scores[index]
	higher, tiesBefore := 0, 0
	for j, key := range artists {
		if key != artist {
			continue
		}
		value := scores[j]
		if value > mine {
			higher++
		} else if value == mine && j < index {
			tiesBefore++
		}
	}
	rank := 1 + higher + tiesBefore
	return &rank
}

package picker

import (
	"math"
	"sort"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/names"
	"github.com/rxavier/spica/internal/tags"
)

const (
	RepeatWindow       = 40
	RecencyHalfLife    = 12
	Cap                = 8.0
	Buckets            = 10
	TransitionWeight   = 8.0
	TransitionDeadband = 0.75
	TagScaleFloor      = 0.05
	BPMScaleFloor      = 0.05
	ChainQuantile      = 0.10
	ChainWeight        = 8.0
)

var Ramp = map[string]float64{
	"artist": Cap / 8,
	"track":  Cap / 4,
}

type TransitionAxis struct {
	Name   string
	Weight float64
}

var TransitionAxes = []TransitionAxis{
	{"energy", 0.4},
	{"valence", 0.2},
	{"acousticness", 0.15},
	{"danceability", 0.15},
	{"bpm", 0.1},
}

// EffectiveYear is the same year the model sees: MusicBrainz first release, then album.
func EffectiveYear(row *model.Track) int {
	if row == nil {
		return 0
	}
	if row.MbzYear != 0 {
		return row.MbzYear
	}
	return row.Year
}

// GenreKey is a track's primary genre folded through the operator's canonical
// genre mapping, so merged/aliased labels count as one genre for repeat penalties.
func GenreKey(row *model.Track) string {
	if row == nil {
		return ""
	}
	name := genres.Canonical(row.Genre, true)
	if name == "" {
		return ""
	}
	return genres.Fold(name)
}

// EffectiveArtist is the guard's artist key: album artist, normalised.
func EffectiveArtist(row *model.Track) string {
	if row == nil {
		return ""
	}
	name := row.AlbumArtist
	if name == "" {
		name = row.Artist
	}
	return names.NameKey(name)
}

// AxisPenalty is the logit cost of a recency-weighted count on an axis.
func AxisPenalty(axis string, count float64, window int) float64 {
	if window <= 0 {
		window = RepeatWindow
	}
	ramp, ok := Ramp[axis]
	if !ok {
		ramp = Cap / math.Max(1, float64(window))
	}
	return math.Min(Cap, ramp*count)
}

type EraBuckets struct {
	Edges []int
}

func (b EraBuckets) Valid() bool { return len(b.Edges) > 0 }

// Of returns the bucket index for year, or -1 when unknown.
func (b EraBuckets) Of(year int) int {
	if year <= 0 || len(b.Edges) == 0 {
		return -1
	}
	return sort.SearchInts(b.Edges, year)
}

func EraBucketsOf(rows []*model.Track, count int) EraBuckets {
	if count <= 0 {
		count = Buckets
	}
	years := make([]int, 0, len(rows))
	for _, row := range rows {
		if y := EffectiveYear(row); y > 0 {
			years = append(years, y)
		}
	}
	if len(years) == 0 {
		return EraBuckets{}
	}
	sort.Ints(years)
	seen := map[int]bool{}
	edges := make([]int, 0, count-1)
	for i := 1; i < count; i++ {
		idx := int(math.RoundToEven(float64(i*len(years))/float64(count))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(years) {
			idx = len(years) - 1
		}
		if !seen[years[idx]] {
			seen[years[idx]] = true
			edges = append(edges, years[idx])
		}
	}
	sort.Ints(edges)
	return EraBuckets{Edges: edges}
}

type DurationCDF struct {
	Durations []int
}

func (c DurationCDF) Valid() bool { return len(c.Durations) > 0 }

func (c DurationCDF) Percentile(duration int) float64 {
	if duration <= 0 || len(c.Durations) == 0 {
		return 1.0
	}
	left := sort.SearchInts(c.Durations, duration)
	right := sort.Search(len(c.Durations), func(i int) bool { return c.Durations[i] > duration })
	return float64(left+right) / (2.0 * float64(len(c.Durations)))
}

func (c DurationCDF) Shortness(duration int) float64 {
	rank := c.Percentile(duration)
	return math.Max(0, (ChainQuantile-rank)/ChainQuantile)
}

func DurationCDFOf(rows []*model.Track) DurationCDF {
	values := make([]int, 0, len(rows))
	for _, row := range rows {
		if row.Duration > 0 {
			values = append(values, row.Duration)
		}
	}
	sort.Ints(values)
	return DurationCDF{Durations: values}
}

type TransitionScale struct {
	Energy       float64
	Valence      float64
	Acousticness float64
	Danceability float64
	BPM          float64
}

func DefaultTransitionScale() TransitionScale {
	return TransitionScale{Energy: 0.30, Valence: 0.32, Acousticness: 0.34, Danceability: 0.20, BPM: 0.42}
}

func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	pos := (float64(len(sorted) - 1)) * p
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	return sorted[lo] + (sorted[hi]-sorted[lo])*(pos-float64(lo))
}

func iqr(values []float64, floor float64) *float64 {
	if len(values) < 8 {
		return nil
	}
	v := math.Max(floor, percentile(values, 0.75)-percentile(values, 0.25))
	return &v
}

func TransitionScaleOf(rows []*model.Track, tagMap map[string][]float32, bpmMap map[string]float64) TransitionScale {
	tagValues := map[string][]float64{
		"energy": {}, "valence": {}, "acousticness": {}, "danceability": {},
	}
	bpm := make([]float64, 0)
	for _, row := range rows {
		if values, ok := tagMap[row.ID]; ok {
			for name := range tagValues {
				if idx, ok := tags.Target[name]; ok && idx < len(values) {
					tagValues[name] = append(tagValues[name], float64(values[idx]))
				}
			}
		}
		if v := bpmMap[row.ID]; v > 0 {
			bpm = append(bpm, math.Log2(v))
		}
	}
	def := DefaultTransitionScale()
	pick := func(v *float64, d float64) float64 {
		if v == nil {
			return d
		}
		return *v
	}
	return TransitionScale{
		Energy:       pick(iqr(tagValues["energy"], TagScaleFloor), def.Energy),
		Valence:      pick(iqr(tagValues["valence"], TagScaleFloor), def.Valence),
		Acousticness: pick(iqr(tagValues["acousticness"], TagScaleFloor), def.Acousticness),
		Danceability: pick(iqr(tagValues["danceability"], TagScaleFloor), def.Danceability),
		BPM:          pick(iqr(bpm, BPMScaleFloor), def.BPM),
	}
}

// Enabled returns the repeat-penalty toggles that are on, in stable order.
func Enabled(station *config.Station) []string {
	var axes []string
	if station.PenalizeGenreVal {
		axes = append(axes, "genre")
	}
	if station.PenalizeYearVal {
		axes = append(axes, "year")
	}
	if station.PenalizeArtistVal {
		axes = append(axes, "artist")
	}
	return axes
}

type RecentCounts struct {
	Genre  map[string]float64
	Year   map[int]float64
	Artist map[string]float64
}

func weightedIDs(ids []string, halfLife float64) ([]string, []float64) {
	filtered := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			filtered = append(filtered, id)
		}
	}
	if len(filtered) == 0 {
		return nil, nil
	}
	if halfLife < 1 {
		halfLife = 1
	}
	n := len(filtered)
	raw := make([]float64, n)
	sum := 0.0
	for i := range filtered {
		age := float64(n - 1 - i)
		raw[i] = float64(float32(math.Pow(0.5, age/halfLife)))
		sum += raw[i]
	}
	weights := make([]float64, n)
	for i := range raw {
		weights[i] = raw[i] * (float64(n) / sum)
	}
	return filtered, weights
}

// RecentCounts sums recency-weighted genre/year/artist counts over picked track ids.
func ComputeRecentCounts(ids []string, byID map[string]*model.Track, buckets EraBuckets, halfLife float64) RecentCounts {
	filtered, weights := weightedIDs(ids, halfLife)
	out := RecentCounts{
		Genre:  map[string]float64{},
		Year:   map[int]float64{},
		Artist: map[string]float64{},
	}
	for i, id := range filtered {
		row := byID[id]
		if row == nil {
			continue
		}
		w := weights[i]
		if genre := GenreKey(row); genre != "" {
			out.Genre[genre] += w
		}
		if era := buckets.Of(EffectiveYear(row)); era >= 0 {
			out.Year[era] += w
		}
		if artist := EffectiveArtist(row); artist != "" {
			out.Artist[artist] += w
		}
	}
	return out
}

// TrackCounts sums recency-weighted counts of picked track ids themselves.
func TrackCounts(ids []string, halfLife float64) map[string]float64 {
	filtered, weights := weightedIDs(ids, halfLife)
	out := map[string]float64{}
	for i, id := range filtered {
		out[id] += weights[i]
	}
	return out
}

func PenaltyForRows(rows []*model.Track, counts RecentCounts, buckets EraBuckets, axes []string, window int) []float64 {
	penalty := make([]float64, len(rows))
	if len(axes) == 0 {
		return penalty
	}
	has := func(axis string) bool {
		for _, a := range axes {
			if a == axis {
				return true
			}
		}
		return false
	}
	for i, row := range rows {
		if has("genre") {
			if genre := GenreKey(row); genre != "" {
				penalty[i] += AxisPenalty("genre", counts.Genre[genre], window)
			}
		}
		if has("year") {
			if era := buckets.Of(EffectiveYear(row)); era >= 0 {
				penalty[i] += AxisPenalty("year", counts.Year[era], window)
			}
		}
		if has("artist") {
			if artist := EffectiveArtist(row); artist != "" {
				penalty[i] += AxisPenalty("artist", counts.Artist[artist], window)
			}
		}
	}
	return penalty
}

func TrackPenaltyForRows(rows []*model.Track, counts map[string]float64, window int) []float64 {
	penalty := make([]float64, len(rows))
	if len(counts) == 0 {
		return penalty
	}
	for i, row := range rows {
		if count := counts[row.ID]; count != 0 {
			penalty[i] = AxisPenalty("track", count, window)
		}
	}
	return penalty
}

func ChainPenalty(rows []*model.Track, cdf DurationCDF, lastDuration int, weight float64) []float64 {
	penalty := make([]float64, len(rows))
	if !cdf.Valid() {
		return penalty
	}
	previous := cdf.Shortness(lastDuration)
	if previous <= 0 {
		return penalty
	}
	if weight == 0 {
		weight = ChainWeight
	}
	for i, row := range rows {
		penalty[i] = weight * previous * cdf.Shortness(row.Duration)
	}
	return penalty
}

func TransitionPenalty(rows []*model.Track, tagMap map[string][]float32, bpmMap map[string]float64,
	scale *TransitionScale, recentIDs []string, weight, deadband float64, axes []TransitionAxis) []float64 {
	penalty := make([]float64, len(rows))
	if scale == nil {
		return penalty
	}
	if weight == 0 {
		weight = TransitionWeight
	}
	if deadband == 0 {
		deadband = TransitionDeadband
	}
	if axes == nil {
		axes = TransitionAxes
	}
	var lastTags []float32
	lastBPM := 0.0
	for i := len(recentIDs) - 1; i >= 0; i-- {
		id := recentIDs[i]
		if tags, ok := tagMap[id]; ok || bpmMap[id] > 0 {
			lastTags = tags
			lastBPM = bpmMap[id]
			if ok || bpmMap[id] > 0 {
				break
			}
		}
	}
	if lastTags == nil && lastBPM <= 0 {
		return penalty
	}
	axisWeights := map[string]float64{}
	for _, a := range TransitionAxes {
		axisWeights[a.Name] = a.Weight
	}
	for i, row := range rows {
		tagsVals, hasTags := tagMap[row.ID]
		bpm := bpmMap[row.ID]
		cost := 0.0
		if hasTags && lastTags != nil {
			for _, axis := range axes {
				if axis.Name == "bpm" {
					continue
				}
				idx, ok := tags.Target[axis.Name]
				if !ok || idx >= len(tagsVals) || idx >= len(lastTags) {
					continue
				}
				var axisScale float64
				switch axis.Name {
				case "energy":
					axisScale = scale.Energy
				case "valence":
					axisScale = scale.Valence
				case "acousticness":
					axisScale = scale.Acousticness
				case "danceability":
					axisScale = scale.Danceability
				}
				if axisScale <= 0 {
					continue
				}
				delta := math.Abs(float64(tagsVals[idx]) - float64(lastTags[idx]))
				excess := math.Max(0, delta/axisScale-deadband)
				cost += axis.Weight * excess
			}
		}
		if bpm > 0 && lastBPM > 0 && scale.BPM > 0 {
			delta := math.Abs(math.Log2(bpm) - math.Log2(lastBPM))
			delta = math.Abs(delta - math.Round(delta))
			excess := math.Max(0, delta/scale.BPM-deadband)
			w := 0.5
			if v, ok := axisWeights["bpm"]; ok {
				w = v
			}
			cost += w * excess
		}
		penalty[i] = math.Min(weight, weight*cost)
	}
	return penalty
}

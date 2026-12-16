package picker

import (
	"math"
	"math/rand"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/tags"
)

// Scorer is the ranker inference surface the picker needs.
type Scorer interface {
	Score(context [][]float32, candidates [][]float32, chunk int) ([]float32, error)
}

// LibraryView is the source of index, feature and model data.
type LibraryView interface {
	StationRows(station *config.Station) []*model.Track
	PlayableTracks() ([]*model.Track, error)
	ReadRecent(station *config.Station, history []map[string]any, queued []string, need int) Recent
	ShapeOf(station *config.Station) Shape
	EraBuckets(station *config.Station) EraBuckets
	DurationCDF(station *config.Station) DurationCDF
	TransitionScale(station *config.Station) TransitionScale
	Embeddings() *EmbeddingsView
	Ranker() Scorer
	Tags() map[string][]float32
	BPM() map[string]float64
	TracksByIDs(ids []string) map[string]*model.Track
	DurationOf(trackID string) int
	Full(row *model.Track) *model.Track
	AlbumOf(trackID string) string
	ArtistsByIDs(ids []string) map[string]string
}

// EmbeddingsView is the picker's read shape for feature-store embeddings.
type EmbeddingsView struct {
	IDs     []string
	Rows    map[string]int
	Vectors []float32
	Width   int
}

func (e *EmbeddingsView) Has(id string) bool {
	if e == nil {
		return false
	}
	_, ok := e.Rows[id]
	return ok
}

func (e *EmbeddingsView) Vector(id string) []float32 {
	if e == nil {
		return nil
	}
	idx, ok := e.Rows[id]
	if !ok {
		return nil
	}
	return e.Vectors[idx*e.Width : (idx+1)*e.Width]
}

func roundN(v float64, n int) float64 {
	scale := math.Pow(10, float64(n))
	return math.RoundToEven(v*scale) / scale
}

func round3(v float64) float64 { return roundN(v, 3) }

func firstOr(values []string, def string) string {
	if len(values) > 0 {
		return values[0]
	}
	return def
}

type ladderRung struct {
	trackPicks  int
	artistPicks int
	albums      bool
}

func ladder(shape Shape) []ladderRung {
	return []ladderRung{
		{shape.TrackWindow, shape.ArtistWindow, true},
		{0, shape.ArtistWindow, true},
		{0, 0, true},
		{0, 0, false},
	}
}

// Candidates returns E minus X, relaxing the windows only when they leave nothing.
func Candidates(lib LibraryView, station *config.Station, recent *Recent, shape *Shape, history []map[string]any, queued []string, logf func(string)) ([]*model.Track, error) {
	sh := ShapeOf(nil)
	if shape != nil {
		sh = *shape
	} else {
		sh = lib.ShapeOf(station)
	}
	if recent == nil {
		need := sh.TrackWindow
		if sh.ArtistWindow > need {
			need = sh.ArtistWindow
		}
		r := lib.ReadRecent(station, history, queued, need)
		recent = &r
	}
	rows := lib.StationRows(station)
	if len(rows) == 0 {
		var err error
		rows, err = lib.PlayableTracks()
		if err != nil {
			return nil, err
		}
		if logf != nil {
			logf("picker: " + station.ID + " matched nothing; using the whole library")
		}
	}
	for _, rung := range ladder(sh) {
		tp, ap := rung.trackPicks, rung.artistPicks
		blocked := GuardsFor(lib, station, &tp, &ap, rung.albums, *recent)
		out := make([]*model.Track, 0, len(rows))
		for _, row := range rows {
			if blocked.Allows(row) {
				out = append(out, row)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return append([]*model.Track(nil), rows...), nil
}

// ContextVectors returns the model context, oldest first.
func ContextVectors(lib LibraryView, station *config.Station, embeddings *EmbeddingsView,
	recent *Recent, history []map[string]any, queued []string) [][]float32 {
	if embeddings == nil {
		return nil
	}
	if recent == nil {
		r := lib.ReadRecent(station, history, queued, ReadPicks)
		recent = &r
	}
	plays := recent.Plays
	if len(plays) == 0 {
		return nil
	}
	ids := []string{entryID(plays[len(plays)-1])}
	for i := len(plays) - 2; i >= 0; i-- {
		entry := plays[i]
		if !IsPick(entry) {
			break
		}
		ids = append(ids, entryID(entry))
		if len(ids) >= ContextSize {
			break
		}
	}
	for i, j := 0, len(ids)-1; i < j; i, j = i+1, j-1 {
		ids[i], ids[j] = ids[j], ids[i]
	}
	out := make([][]float32, 0, len(ids))
	for _, id := range ids {
		if id != "" && embeddings.Has(id) {
			out = append(out, embeddings.Vector(id))
		}
	}
	return out
}

func finite(values []float32) bool {
	for _, v := range values {
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
			return false
		}
	}
	return true
}

// PickOptions lets the simulator override only the pool/draw sampling stages
// while keeping the production candidate, guard and penalty path.
type PickOptions struct {
	TopCandidates func(scores []float32, station *config.Station, rows []*model.Track, rng *rand.Rand, artists []string) []int
	Draw          func(scores []float32, top []int, station *config.Station, rng *rand.Rand) int
}

// PickNext chooses one track for the station, or nil when nothing is playable.
func PickNext(lib LibraryView, station *config.Station, rng *rand.Rand,
	history []map[string]any, queued []string, escape *bool, chain bool, logf func(string)) (*Pick, error) {
	return PickNextWithOptions(lib, station, rng, history, queued, escape, chain, logf, nil)
}

// PickNextWithOptions is PickNext with optional pool/draw hooks for simulations.
func PickNextWithOptions(lib LibraryView, station *config.Station, rng *rand.Rand,
	history []map[string]any, queued []string, escape *bool, chain bool, logf func(string),
	opts *PickOptions) (*Pick, error) {
	if rng == nil {
		rng = rand.New(rand.NewSource(1))
	}
	stationShape := lib.ShapeOf(station)
	need := stationShape.TrackWindow
	if stationShape.ArtistWindow > need {
		need = stationShape.ArtistWindow
	}
	if stationShape.TrackRepeatWindow > need {
		need = stationShape.TrackRepeatWindow
	}
	recent := lib.ReadRecent(station, history, queued, need)
	rows, err := Candidates(lib, station, &recent, &stationShape, history, queued, logf)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}

	axes := Enabled(station)
	var tagMap map[string][]float32
	if station.ExcludeInstrumental || station.PenalizeTransitionVal() {
		tagMap = lib.Tags()
	}
	var bpmMap map[string]float64
	if station.PenalizeTransitionVal() {
		bpmMap = lib.BPM()
	}
	var transitionScale *TransitionScale
	if station.PenalizeTransitionVal() {
		s := lib.TransitionScale(station)
		transitionScale = &s
	}
	if station.ExcludeInstrumental && len(tagMap) > 0 {
		kept := make([]*model.Track, 0, len(rows))
		for _, row := range rows {
			vals, ok := tagMap[row.ID]
			if !ok || !tags.Instrumental(vals) {
				kept = append(kept, row)
			}
		}
		if len(kept) > 0 {
			rows = kept
		}
	}

	escapeFired := false
	if (escape == nil && history == nil) || (escape != nil && *escape) {
		rows = ApplyYearEscape(station, stationShape, rows, recent, lib.TracksByIDs, true)
		escapeFired = YearEscapeFired(station.ID)
	}

	labels := append([]string(nil), axes...)
	if station.PenalizeTransitionVal() {
		labels = append(labels, "transition")
	}

	embeddings := lib.Embeddings()
	ranker := lib.Ranker()
	context := ContextVectors(lib, station, embeddings, &recent, history, queued)

	analysed := make([]*model.Track, 0)
	if embeddings != nil {
		for _, row := range rows {
			if embeddings.Has(row.ID) {
				analysed = append(analysed, row)
			}
		}
	}
	coverage := 0.0
	if len(rows) > 0 {
		coverage = float64(len(analysed)) / float64(len(rows))
	}
	randomPick := func(choice []*model.Track, strategy, reason string) *Pick {
		row := choice[rng.Intn(len(choice))]
		yr := EffectiveYear(row)
		cov := round3(coverage)
		return &Pick{
			Track: lib.Full(row), Reason: reason, Strategy: strategy,
			Coverage: &cov, Year: &yr, YearEscape: escapeFired,
			Candidates: len(rows), Penalties: labels,
		}
	}

	if ranker == nil || len(context) == 0 || len(analysed) == 0 || coverage < config.AnalysisCoverageFloor {
		strategy, reason := "random", "Random"
		if len(context) > 0 && len(analysed) > 0 {
			strategy, reason = "random-partial", "Random"
		}
		return randomPick(rows, strategy, reason), nil
	}

	matrix := make([][]float32, len(analysed))
	for i, row := range analysed {
		matrix[i] = embeddings.Vector(row.ID)
	}
	raw, err := ranker.Score(context, matrix, config.RankerChunk)
	if err != nil {
		return randomPick(analysed, "random", "Random"), nil
	}
	if len(raw) != len(analysed) || !finite(raw) {
		return randomPick(analysed, "random", "Random"), nil
	}

	ceiling := raw[0]
	for _, v := range raw[1:] {
		if v > ceiling {
			ceiling = v
		}
	}
	scores := append([]float32(nil), raw...)
	picks := recent.Picks()
	pickIDs := make([]string, 0, len(picks))
	for _, e := range picks {
		pickIDs = append(pickIDs, entryID(e))
	}

	var counts *RecentCounts
	var buckets EraBuckets
	if len(axes) > 0 {
		buckets = lib.EraBuckets(station)
		start := len(pickIDs) - stationShape.RepeatWindow
		if start < 0 {
			start = 0
		}
		byID := lib.TracksByIDs(pickIDs[start:])
		c := ComputeRecentCounts(pickIDs[start:], byID, buckets, float64(stationShape.HalfLife))
		counts = &c
		pen := PenaltyForRows(analysed, c, buckets, axes, stationShape.RepeatWindow)
		for i := range scores {
			scores[i] -= float32(pen[i])
		}
	}
	startTrack := len(pickIDs) - stationShape.TrackRepeatWindow
	if startTrack < 0 {
		startTrack = 0
	}
	trackSeen := TrackCounts(pickIDs[startTrack:], float64(stationShape.TrackHalfLife))
	{
		pen := TrackPenaltyForRows(analysed, trackSeen, stationShape.TrackRepeatWindow)
		for i := range scores {
			scores[i] -= float32(pen[i])
		}
	}
	currentIDs := []string{}
	if station.PenalizeTransitionVal() && (len(tagMap) > 0 || len(bpmMap) > 0) {
		if len(recent.Plays) > 0 {
			currentIDs = []string{entryID(recent.Plays[len(recent.Plays)-1])}
		}
		pen := TransitionPenalty(analysed, tagMap, bpmMap, transitionScale, currentIDs, 0, 0, nil)
		for i := range scores {
			scores[i] -= float32(pen[i])
		}
	}

	var chainScores []float64
	chainActive := false
	if chain && len(recent.Plays) > 0 {
		lastID := entryID(recent.Plays[len(recent.Plays)-1])
		cdf := lib.DurationCDF(station)
		lastDuration := lib.DurationOf(lastID)
		chainActive = cdf.Shortness(lastDuration) > 0
		if chainActive {
			chainScores = ChainPenalty(analysed, cdf, lastDuration, 0)
			for i := range scores {
				scores[i] -= float32(chainScores[i])
			}
		}
	}

	artistKeys := make([]string, len(analysed))
	for i, row := range analysed {
		artistKeys[i] = EffectiveArtist(row)
	}
	var pool []int
	var index int
	topFn := TopCandidates
	if opts != nil && opts.TopCandidates != nil {
		topFn = opts.TopCandidates
	}
	drawFn := Draw
	if opts != nil && opts.Draw != nil {
		drawFn = opts.Draw
	}
	pool = topFn(scores, station, analysed, rng, artistKeys)
	index = drawFn(scores, pool, station, rng)
	row := analysed[index]
	if chainActive {
		labels = append(labels, "fragment chain")
	}
	artistRank := ArtistRank(scores, analysed, index, artistKeys)

	penaltyDetail := map[string]float64{}
	if counts != nil {
		if hasAxis(axes, "genre") {
			genre := row.Genre
			if genre != "" {
				penaltyDetail["genre"] = round3(AxisPenalty("genre", counts.Genre[genre], stationShape.RepeatWindow))
			} else {
				penaltyDetail["genre"] = 0
			}
		}
		if hasAxis(axes, "year") {
			era := buckets.Of(EffectiveYear(row))
			if era >= 0 {
				penaltyDetail["year"] = round3(AxisPenalty("year", counts.Year[era], stationShape.RepeatWindow))
			} else {
				penaltyDetail["year"] = 0
			}
		}
		if hasAxis(axes, "artist") {
			artist := EffectiveArtist(row)
			if artist != "" {
				penaltyDetail["artist"] = round3(AxisPenalty("artist", counts.Artist[artist], stationShape.RepeatWindow))
			} else {
				penaltyDetail["artist"] = 0
			}
		}
	}
	if station.PenalizeTransitionVal() && (len(tagMap) > 0 || len(bpmMap) > 0) {
		pen := TransitionPenalty([]*model.Track{row}, tagMap, bpmMap, transitionScale, currentIDs, 0, 0, nil)
		penaltyDetail["transition"] = round3(pen[0])
	}
	if chainActive {
		penaltyDetail["fragment chain"] = round3(chainScores[index])
	}
	trackCost := AxisPenalty("track", trackSeen[row.ID], stationShape.TrackRepeatWindow)
	if trackCost != 0 {
		penaltyDetail["track"] = round3(trackCost)
	}

	var shown []int
	if station.PickMode == "argmax" {
		k := len(scores)
		if k > 8 {
			k = 8
		}
		shown = Diverse(scores, analysed, k, nil, artistKeys)
	} else {
		shown = append([]int(nil), pool...)
		if len(shown) > 64 {
			shown = shown[:64]
		}
	}
	top := make([]map[string]any, 0, len(shown))
	for _, i := range shown {
		cand := analysed[i]
		top = append(top, map[string]any{
			"id": cand.ID, "artist": cand.Artist, "title": cand.Title,
			"year": EffectiveYear(cand),
			"raw":  round3(float64(raw[i])), "score": round3(float64(scores[i])),
		})
	}
	found := false
	for _, entry := range top {
		if entry["id"] == row.ID {
			found = true
			break
		}
	}
	if !found {
		entry := map[string]any{
			"id": row.ID, "artist": row.Artist, "title": row.Title,
			"year": EffectiveYear(row),
			"raw":  round3(float64(raw[index])), "score": round3(float64(scores[index])),
		}
		if len(top) > 0 {
			top[len(top)-1] = entry
		} else {
			top = append(top, entry)
		}
	}
	cov := round3(coverage)
	score := round3(float64(raw[index]))
	post := round3(float64(scores[index]))
	ceil := round3(float64(ceiling))
	year := EffectiveYear(row)
	return &Pick{
		Track: lib.Full(row), Reason: "Ranker", Strategy: station.PickMode,
		Coverage: &cov, Score: &score, Post: &post, Ceiling: &ceil,
		Year: &year, ArtistRank: artistRank, PenaltyDetail: penaltyDetail,
		YearEscape: escapeFired, Candidates: len(rows), Penalties: labels, Top: top,
	}, nil
}

func hasAxis(axes []string, axis string) bool {
	for _, a := range axes {
		if a == axis {
			return true
		}
	}
	return false
}

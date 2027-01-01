package picker

import (
	"fmt"
	"math"
	"math/rand"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/model"
)

// Scorer is the ranker inference surface the picker needs.
type Scorer interface {
	Score(context [][]float32, candidates [][]float32, chunk int) ([]float32, error)
}

// LibraryView is the source of index, feature and model data.
type LibraryView interface {
	StationRows(station *config.Station) ([]*model.Track, error)
	PlayableTracks() ([]*model.Track, error)
	ReadRecent(station *config.Station, history []map[string]any, queued []string, need int) Recent
	ShapeOf(station *config.Station) (Shape, error)
	DurationCDF(station *config.Station) (DurationCDF, error)
	TransitionScale(station *config.Station) (TransitionScale, error)
	Embeddings() (*EmbeddingsView, error)
	Ranker() (Scorer, error)
	Tags() (map[string][]float32, error)
	BPM() (map[string]float64, error)
	TracksByIDs(ids []string) (map[string]*model.Track, error)
	DurationOf(trackID string) (int, error)
	Full(row *model.Track) *model.Track
	AlbumOf(trackID string) (string, error)
	ArtistsByIDs(ids []string) (map[string]string, error)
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

// Round3 rounds a value to three decimal places, matching Python's ties-to-even.
func Round3(v float64) float64 { return math.RoundToEven(v*1000) / 1000 }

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
func Candidates(lib LibraryView, station *config.Station, recent *Recent, shape *Shape, history []map[string]any, queued []string, excluded map[string]bool, logf func(string)) ([]*model.Track, error) {
	sh := ShapeOf(nil)
	if shape != nil {
		sh = *shape
	} else {
		var err error
		sh, err = lib.ShapeOf(station)
		if err != nil {
			return nil, err
		}
	}
	if recent == nil {
		need := sh.TrackWindow
		if sh.ArtistWindow > need {
			need = sh.ArtistWindow
		}
		r := lib.ReadRecent(station, history, queued, need)
		recent = &r
	}
	rows, err := lib.StationRows(station)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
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
		blocked, err := GuardsFor(lib, station, &tp, &ap, rung.albums, *recent)
		if err != nil {
			return nil, err
		}
		out := make([]*model.Track, 0, len(rows))
		for _, row := range rows {
			if blocked.Allows(row) && !excluded[row.ID] {
				out = append(out, row)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return filterExcluded(rows, excluded), nil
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
	ids := make([]string, 0, ContextSize)
	started := false
	for i := len(plays) - 1; i >= 0; i-- {
		entry := plays[i]
		if IsSkipped(entry) {
			continue
		}
		if !started {
			started = true
			ids = append(ids, entryID(entry))
			continue
		}
		if !IsPick(entry) && !IsRuntimeAiring(entry) {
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

// PickOptions lets the simulator override the pool/draw sampling stages and
// budget parameters while keeping the production candidate, guard and penalty path.
type PickOptions struct {
	TopCandidates func(scores []float32, station *config.Station, rows []*model.Track, rng *rand.Rand, artists []string, shape *Shape) []int
	Draw          func(scores []float32, top []int, station *config.Station, rng *rand.Rand) int
	StyleAnchor   *StyleAnchorParams
	Year          *YearParams
	Directive     *directive.State
	ExcludeIDs    map[string]bool
	SkipIDs       map[string]bool
}

// PickNext chooses one track for the station, or nil when nothing is playable.
func PickNext(lib LibraryView, station *config.Station, rng *rand.Rand,
	history []map[string]any, queued []string, chain bool, logf func(string)) (*Pick, error) {
	return PickNextWithOptions(lib, station, rng, history, queued, chain, logf, nil)
}

// PickNextWithOptions is PickNext with optional pool/draw hooks for simulations.
func PickNextWithOptions(lib LibraryView, station *config.Station, rng *rand.Rand,
	history []map[string]any, queued []string, chain bool, logf func(string),
	opts *PickOptions) (*Pick, error) {
	if rng == nil {
		rng = rand.New(rand.NewSource(1))
	}
	stationShape, err := lib.ShapeOf(station)
	if err != nil {
		return nil, err
	}
	need := stationShape.TrackWindow
	if stationShape.ArtistWindow > need {
		need = stationShape.ArtistWindow
	}
	if stationShape.TrackRepeatWindow > need {
		need = stationShape.TrackRepeatWindow
	}
	recent := lib.ReadRecent(station, history, queued, need)
	if opts != nil {
		recent = recent.WithSkipped(opts.SkipIDs)
	}
	var dir *directive.State
	var excluded map[string]bool
	if opts != nil {
		dir = opts.Directive
		excluded = opts.ExcludeIDs
	}
	rows, err := Candidates(lib, station, &recent, &stationShape, history, queued, excluded, logf)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	directiveActive := dir != nil && dir.Active()
	embeddings, err := lib.Embeddings()
	if err != nil {
		return nil, err
	}
	var tagMap map[string][]float32
	if station.PenalizeTransitionVal() || station.PreventStyleAnchoringVal ||
		(directiveActive && dir.Kind == directive.KindEnergy) {
		tagMap, err = lib.Tags()
		if err != nil {
			return nil, err
		}
	}
	directiveUnusable := false
	if directiveActive {
		usable := true
		switch dir.Kind {
		case directive.KindEnergy:
			usable = hasEnergyTag(tagMap, dir.ReferenceID)
		case directive.KindStyle:
			usable = embeddings != nil && embeddings.Has(dir.ReferenceID)
		}
		if !usable {
			directiveActive = false
			directiveUnusable = true
		}
	}
	var dirOutcome directiveOutcome
	if directiveActive {
		stationRows, err := lib.StationRows(station)
		if err != nil {
			return nil, err
		}
		if len(stationRows) == 0 {
			stationRows, err = lib.PlayableTracks()
			if err != nil {
				return nil, err
			}
		}
		dirOutcome = applyDirective(rows, stationRows, embeddings, tagMap, dir)
		rows = dirOutcome.Rows
		if len(rows) == 0 {
			return nil, nil
		}
	}
	directiveApplied := dirOutcome.Applied
	picks := recent.RankingPicks()
	pickIDs := make([]string, 0, len(picks))
	for _, e := range picks {
		pickIDs = append(pickIDs, entryID(e))
	}
	axes := Enabled(station)
	if directiveApplied {
		axes = withoutAxis(axes, "year")
	}
	artistEnabled := hasAxis(axes, "artist")
	styleAnchorEnabled := station.PreventStyleAnchoringVal && !directiveApplied
	transitionEnabled := station.PenalizeTransitionVal() && !directiveApplied
	if tagMap == nil && (transitionEnabled || styleAnchorEnabled) {
		tagMap, err = lib.Tags()
		if err != nil {
			return nil, err
		}
	}
	needsBPM := transitionEnabled || styleAnchorEnabled
	var bpmMap map[string]float64
	if needsBPM {
		bpmMap, err = lib.BPM()
		if err != nil {
			return nil, err
		}
	}
	var transitionScale *TransitionScale
	if needsBPM {
		s, err := lib.TransitionScale(station)
		if err != nil {
			return nil, err
		}
		transitionScale = &s
	}

	tracksByID, err := lib.TracksByIDs(pickIDs)
	if err != nil {
		return nil, err
	}
	baseKeep := keepAtLeast(rows)
	yearFired := false
	var yearSnap *YearSnapshot
	if !directiveApplied {
		yearParams := DefaultYearParams(stationShape)
		if opts != nil && opts.Year != nil {
			yearParams = opts.Year.withDefaults(stationShape)
		}
		yearSnap = ComputeYear(pickIDs, tracksByID, yearParams)
		yearFlags := pickEscapeFlags(picks, "year_escape")
		rows, yearFired = ApplyYearEscape(yearSnap, rows, yearFlags, baseKeep)
	}

	styleFired := false
	var styleAnchorSnap *StyleAnchorSnapshot
	if styleAnchorEnabled {
		styleAnchorParams := DefaultStyleAnchorParams()
		if opts != nil && opts.StyleAnchor != nil {
			styleAnchorParams = opts.StyleAnchor.withDefaults()
		}
		styleAnchorSnap = ComputeStyleAnchor(pickIDs, tagMap, bpmMap, transitionScale, styleAnchorParams)
		styleFlags := pickEscapeFlags(picks, "style_escape")
		rows, styleFired = ApplyStyleAnchorEscape(styleAnchorSnap, rows, styleFlags, baseKeep)
	}

	labels := append([]string(nil), axes...)
	if transitionEnabled {
		labels = append(labels, "transition")
	}
	if styleAnchorEnabled {
		labels = append(labels, "style anchoring")
	}

	directedReason := ""
	directiveGen := int64(0)
	if dirOutcome.Applied {
		directedReason = dirOutcome.Reason
		if dir != nil {
			directiveGen = dir.Generation
		}
	}
	ranker, err := lib.Ranker()
	if err != nil {
		return nil, err
	}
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
		cov := Round3(coverage)
		if dirOutcome.Applied {
			reason = directedReason
		}
		return &Pick{
			Track: lib.Full(row), Reason: reason, Strategy: strategy,
			Coverage: &cov, Year: &yr, YearEscape: yearFired, StyleEscape: styleFired,
			Candidates: len(rows), Penalties: labels, DirectiveApplied: dirOutcome.Applied,
			DirectiveGeneration: directiveGen, DirectiveUnusable: directiveUnusable,
			ResetStyleAnchor: dirOutcome.ResetAnchor,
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
		return nil, fmt.Errorf("ranker score: %w", err)
	}
	if len(raw) != len(analysed) || !finite(raw) {
		if logf != nil {
			logf("picker: ranker returned unusable logits; using a random fallback")
		}
		return randomPick(analysed, "random-fallback", "Random fallback"), nil
	}

	ceiling := raw[0]
	for _, v := range raw[1:] {
		if v > ceiling {
			ceiling = v
		}
	}
	scores := append([]float32(nil), raw...)

	var artistCounts map[string]float64
	if artistEnabled {
		start := len(pickIDs) - stationShape.RepeatWindow
		if start < 0 {
			start = 0
		}
		artistCounts = ComputeRecentCounts(pickIDs[start:], tracksByID, float64(stationShape.HalfLife))
		var weightOf func(string) float64
		if station.WeightArtistsByCatalogVal {
			weightOf = stationShape.ArtistWeight
		}
		pen := PenaltyForRowsWeighted(analysed, artistCounts, stationShape.RepeatWindow, weightOf)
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
	if transitionEnabled && (len(tagMap) > 0 || len(bpmMap) > 0) {
		if latest := recent.LatestPlay(); latest != nil {
			currentIDs = []string{entryID(latest)}
		}
		pen := TransitionPenalty(analysed, tagMap, bpmMap, transitionScale, currentIDs, 0, 0, nil)
		for i := range scores {
			scores[i] -= float32(pen[i])
		}
	}

	var yearCosts []float64
	if yearSnap != nil {
		yearCosts = yearSnap.Penalties(analysed)
		for i := range scores {
			scores[i] -= float32(yearCosts[i])
		}
	}
	var styleCosts []float64
	if styleAnchorSnap != nil {
		styleCosts = styleAnchorSnap.Penalties(analysed)
		for i := range scores {
			scores[i] -= float32(styleCosts[i])
		}
	}

	var chainScores []float64
	chainActive := false
	if latest := recent.LatestPlay(); chain && latest != nil {
		lastID := entryID(latest)
		cdf, err := lib.DurationCDF(station)
		if err != nil {
			return nil, err
		}
		lastDuration, err := lib.DurationOf(lastID)
		if err != nil {
			return nil, err
		}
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
	pool = topFn(scores, station, analysed, rng, artistKeys, &stationShape)
	index = drawFn(scores, pool, station, rng)
	row := analysed[index]
	if chainActive {
		labels = append(labels, "fragment chain")
	}
	artistRank := ArtistRank(scores, analysed, index, artistKeys)

	penaltyDetail := map[string]float64{}
	if artistCounts != nil {
		artist := EffectiveArtist(row)
		if artist != "" {
			weight := 1.0
			if station.WeightArtistsByCatalogVal {
				weight = stationShape.ArtistWeight(artist)
			}
			penaltyDetail["artist"] = Round3(ArtistPenalty(artistCounts[artist], stationShape.RepeatWindow, weight))
		} else {
			penaltyDetail["artist"] = 0
		}
	}
	if yearSnap != nil {
		if index < len(yearCosts) {
			penaltyDetail["year"] = Round3(yearCosts[index])
		} else {
			penaltyDetail["year"] = 0
		}
	}
	if transitionEnabled && (len(tagMap) > 0 || len(bpmMap) > 0) {
		pen := TransitionPenalty([]*model.Track{row}, tagMap, bpmMap, transitionScale, currentIDs, 0, 0, nil)
		penaltyDetail["transition"] = Round3(pen[0])
	}
	if chainActive {
		penaltyDetail["fragment chain"] = Round3(chainScores[index])
	}
	if styleAnchorSnap != nil {
		if index < len(styleCosts) {
			penaltyDetail["style anchoring"] = Round3(styleCosts[index])
		} else {
			penaltyDetail["style anchoring"] = 0
		}
	}
	trackCost := AxisPenalty("track", trackSeen[row.ID], stationShape.TrackRepeatWindow)
	if trackCost != 0 {
		penaltyDetail["track"] = Round3(trackCost)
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
			"raw":  Round3(float64(raw[i])), "score": Round3(float64(scores[i])),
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
			"raw":  Round3(float64(raw[index])), "score": Round3(float64(scores[index])),
		}
		if len(top) > 0 {
			top[len(top)-1] = entry
		} else {
			top = append(top, entry)
		}
	}
	cov := Round3(coverage)
	score := Round3(float64(raw[index]))
	post := Round3(float64(scores[index]))
	ceil := Round3(float64(ceiling))
	year := EffectiveYear(row)
	reason := "Ranker"
	if dirOutcome.Applied {
		reason = directedReason
	}
	return &Pick{
		Track: lib.Full(row), Reason: reason, Strategy: station.PickMode,
		Coverage: &cov, Score: &score, Post: &post, Ceiling: &ceil,
		Year: &year, ArtistRank: artistRank, PenaltyDetail: penaltyDetail,
		YearEscape: yearFired, StyleEscape: styleFired,
		Candidates: len(rows), Penalties: labels, Top: top,
		DirectiveApplied: dirOutcome.Applied, DirectiveGeneration: directiveGen,
		DirectiveUnusable: directiveUnusable, ResetStyleAnchor: dirOutcome.ResetAnchor,
	}, nil
}

func withoutAxis(axes []string, axis string) []string {
	out := make([]string, 0, len(axes))
	for _, a := range axes {
		if a != axis {
			out = append(out, a)
		}
	}
	return out
}

func hasAxis(axes []string, axis string) bool {
	for _, a := range axes {
		if a == axis {
			return true
		}
	}
	return false
}

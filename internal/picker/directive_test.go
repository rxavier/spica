package picker

import (
	"fmt"
	"math"
	"math/rand"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/model"
)

func energyTestTags(energy float32) []float32 {
	return styleAnchorTestTags(energy, 0.5, 0.5, 0.5)
}

func TestContextVectorsIgnoreSkippedEntries(t *testing.T) {
	lib := wiredTestLibrary()
	for i := range lib.emb.IDs {
		lib.emb.Vectors[i*lib.emb.Width] = float32(i)
	}
	recent := Recent{Plays: []map[string]any{
		{"id": "cAa", "source": "picker"},
		{"id": "h1", "source": "picker", "skipped": true},
		{"id": "h2", "source": "picker"},
		{"id": "h3", "source": "picker", "skipped": true},
	}}
	ctx := ContextVectors(lib, &config.Station{ID: "s"}, lib.emb, &recent, nil, nil)
	if len(ctx) != 2 {
		t.Fatalf("context len = %d", len(ctx))
	}
	if ctx[0][0] != lib.emb.Vector("cAa")[0] || ctx[1][0] != lib.emb.Vector("h2")[0] {
		t.Fatalf("context = %v", ctx)
	}
}

func TestApplyDirectiveEnergyKnownSmallPool(t *testing.T) {
	rows := make([]*model.Track, 5)
	tagMap := map[string][]float32{}
	values := []float32{0, 0.25, 0.5, 0.75, 1}
	for i, v := range values {
		id := fmt.Sprintf("e%d", i)
		rows[i] = &model.Track{ID: id}
		tagMap[id] = energyTestTags(v)
	}
	tagMap["ref"] = energyTestTags(0.5)
	up := applyDirective(rows, rows, nil, tagMap, &directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirUp, ReferenceID: "ref", Remaining: 4,
	})
	if !up.Applied || len(up.Rows) != 2 || up.Rows[0].ID != "e3" || up.Rows[1].ID != "e4" {
		t.Fatalf("up pool = %+v", up)
	}
	down := applyDirective(rows, rows, nil, tagMap, &directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirDown, ReferenceID: "ref", Remaining: 4,
	})
	if !down.Applied || len(down.Rows) != 2 || down.Rows[0].ID != "e0" || down.Rows[1].ID != "e1" {
		t.Fatalf("down pool = %+v", down)
	}
}

func TestPercentileRankUsesMidrankForMedian(t *testing.T) {
	sorted := []float64{0, 1, 2, 3, 4}
	if got := percentileRank(sorted, 2); got != 0.5 {
		t.Fatalf("median percentile = %v want 0.5", got)
	}
	if got := percentileRank([]float64{1, 1, 1}, 1); got != 0.5 {
		t.Fatalf("tied percentile = %v want 0.5", got)
	}
}

func TestApplyDirectiveStyleMissingAnchorRequestsReset(t *testing.T) {
	emb, rows, stationRows := circleEmbeddings(t)
	dir := &directive.State{
		Kind: directive.KindStyle, ReferenceID: "ref", AnchorID: "gone", Remaining: 4,
	}
	out := applyDirective(rows, stationRows, emb, nil, dir)
	if !out.Applied || !out.ResetAnchor {
		t.Fatalf("missing anchor outcome = %+v", out)
	}
}

func TestExcludedRungCandidatesRelaxTheGuardLadder(t *testing.T) {
	lib := wiredTestLibrary()
	current := &model.Track{ID: "cur", Artist: "Current", AlbumArtist: "Current", AlbumID: "al-cur"}
	old := &model.Track{ID: "old", Artist: "Old", AlbumArtist: "Old", AlbumID: "al-old"}
	fresh := &model.Track{ID: "fresh", Artist: "Fresh", AlbumArtist: "Fresh", AlbumID: "al-fresh"}
	lib.rows = []*model.Track{old, fresh}
	lib.byID = map[string]*model.Track{"cur": current, "old": old, "fresh": fresh}
	lib.albums = map[string]string{"cur": "al-cur", "old": "al-old", "fresh": "al-fresh"}
	lib.shape = Shape{Tracks: 3, Artists: 3, ArtistWindow: 0, TrackWindow: 2, TrackRepeatWindow: 4}
	recent := Recent{Plays: []map[string]any{
		{"id": "old", "source": "picker"},
		{"id": "cur", "source": "picker"},
	}}
	rows, err := Candidates(lib, &config.Station{ID: "s"}, &recent, &lib.shape, nil, nil,
		map[string]bool{"fresh": true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != "old" {
		t.Fatalf("rows after exclusion = %v, want old from the relaxed rung", rows)
	}
}

func TestApplyDirectiveEnergyPercentileLadder(t *testing.T) {
	rows := make([]*model.Track, 200)
	tagMap := map[string][]float32{}
	for i := range rows {
		id := fmt.Sprintf("e%03d", i)
		rows[i] = &model.Track{ID: id}
		tagMap[id] = energyTestTags(float32(i) / float32(len(rows)-1))
	}
	tagMap["ref"] = energyTestTags(0.5)
	values := energyValues(rows, tagMap)
	sorted := sortedValues(values)
	ref := 0.5
	up := applyDirective(rows, rows, nil, tagMap, &directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirUp, ReferenceID: "ref", Remaining: 4,
	})
	if !up.Applied || up.Reason != "Energy up" {
		t.Fatalf("up outcome = %+v", up)
	}
	threshold := quantile(sorted, percentileRank(sorted, ref)+EnergyPercentileJump)
	for _, row := range up.Rows {
		if float64(tagMap[row.ID][1]) < threshold {
			t.Fatalf("row %s below up threshold %v", row.ID, threshold)
		}
	}
	if len(up.Rows) == 0 || len(up.Rows) >= len(rows) {
		t.Fatalf("up pool size = %d", len(up.Rows))
	}
	down := applyDirective(rows, rows, nil, tagMap, &directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirDown, ReferenceID: "ref", Remaining: 4,
	})
	if !down.Applied || down.Reason != "Energy down" {
		t.Fatalf("down outcome = %+v", down)
	}
	threshold = quantile(sorted, percentileRank(sorted, ref)-EnergyPercentileJump)
	for _, row := range down.Rows {
		if float64(tagMap[row.ID][1]) > threshold {
			t.Fatalf("row %s above down threshold %v", row.ID, threshold)
		}
	}
}

func TestApplyDirectiveEnergyStaysInsideMedianHalf(t *testing.T) {
	rows := make([]*model.Track, 200)
	tagMap := map[string][]float32{}
	for i := range rows {
		id := fmt.Sprintf("e%03d", i)
		rows[i] = &model.Track{ID: id}
		tagMap[id] = energyTestTags(float32(i) / float32(len(rows)-1))
	}
	values := energyValues(rows, tagMap)
	sorted := sortedValues(values)
	median := quantile(sorted, 0.5)

	tagMap["low"] = energyTestTags(0.10)
	up := applyDirective(rows, rows, nil, tagMap, &directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirUp, ReferenceID: "low", Remaining: 4,
	})
	if !up.Applied || up.Reason != "Energy up" {
		t.Fatalf("up outcome = %+v", up)
	}
	for _, row := range up.Rows {
		if got := float64(tagMap[row.ID][1]); got < median {
			t.Fatalf("up row %s energy = %v, below median %v", row.ID, got, median)
		}
	}

	tagMap["high"] = energyTestTags(0.90)
	down := applyDirective(rows, rows, nil, tagMap, &directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirDown, ReferenceID: "high", Remaining: 4,
	})
	if !down.Applied || down.Reason != "Energy down" {
		t.Fatalf("down outcome = %+v", down)
	}
	for _, row := range down.Rows {
		if got := float64(tagMap[row.ID][1]); got > median {
			t.Fatalf("down row %s energy = %v, above median %v", row.ID, got, median)
		}
	}
}

func TestApplyDirectiveEnergyUpStaysRelativeInCompressedStation(t *testing.T) {
	rows := make([]*model.Track, 200)
	tagMap := map[string][]float32{}
	for i := range rows {
		id := fmt.Sprintf("e%03d", i)
		rows[i] = &model.Track{ID: id}
		tagMap[id] = energyTestTags(0.80 + 0.20*float32(i)/float32(len(rows)-1))
	}
	tagMap["ref"] = energyTestTags(0.80)
	out := applyDirective(rows, rows, nil, tagMap, &directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirUp, ReferenceID: "ref", Remaining: 4,
	})
	if !out.Applied || out.Reason != "Energy up" {
		t.Fatalf("up outcome = %+v", out)
	}
	values := energyValues(rows, tagMap)
	sorted := sortedValues(values)
	threshold := math.Max(quantile(sorted, percentileRank(sorted, 0.80)+EnergyPercentileJump),
		quantile(sorted, 0.5))
	if threshold >= 0.95 {
		t.Fatalf("compressed-station threshold %v is not relative", threshold)
	}
	for _, row := range out.Rows {
		if got := float64(tagMap[row.ID][1]); got < threshold {
			t.Fatalf("row %s energy = %v, below threshold %v", row.ID, got, threshold)
		}
	}
}

func circleEmbeddings(t *testing.T) (*EmbeddingsView, []*model.Track, []*model.Track) {
	t.Helper()
	emb := &EmbeddingsView{Rows: map[string]int{}, Width: 2}
	ids := []string{"ref"}
	vectors := []float32{1, 0}
	emb.Rows["ref"] = 0
	rows := make([]*model.Track, 0, 400)
	for i := 0; i < 400; i++ {
		id := fmt.Sprintf("s%03d", i)
		angle := 2 * math.Pi * float64(i) / 400
		emb.Rows[id] = len(ids)
		ids = append(ids, id)
		vectors = append(vectors, float32(math.Cos(angle)), float32(math.Sin(angle)))
		rows = append(rows, &model.Track{ID: id})
	}
	emb.IDs = ids
	emb.Vectors = vectors
	stationRows := append([]*model.Track{{ID: "ref"}}, rows...)
	return emb, rows, stationRows
}

func TestApplyDirectiveStyleBandAndStickyAnchor(t *testing.T) {
	emb, rows, stationRows := circleEmbeddings(t)
	dir := &directive.State{Kind: directive.KindStyle, ReferenceID: "ref", Remaining: 4}
	first := applyDirective(rows, stationRows, emb, nil, dir)
	if !first.Applied || first.Reason != "Style change" {
		t.Fatalf("first style outcome = %+v", first)
	}
	refDist, refVals, ok := distanceMap(emb, "ref", stationRows, rows)
	if !ok {
		t.Fatal("ref distance map failed")
	}
	lower := quantile(refVals, StyleTargetQuantile)
	upper := quantile(refVals, StyleTargetCap)
	for _, row := range first.Rows {
		d := refDist[row.ID]
		if d < lower || d > upper {
			t.Fatalf("row %s distance %v outside [%v, %v]", row.ID, d, lower, upper)
		}
	}
	anchor := first.Rows[0]
	dir.AnchorID = anchor.ID
	sticky := applyDirective(rows, stationRows, emb, nil, dir)
	if !sticky.Applied {
		t.Fatalf("sticky style outcome = %+v", sticky)
	}
	anchorDist, anchorVals, ok := distanceMap(emb, anchor.ID, stationRows, rows)
	if !ok {
		t.Fatal("anchor distance map failed")
	}
	hold := quantile(anchorVals, StyleHoldQuantile)
	for _, row := range sticky.Rows {
		if refDist[row.ID] < lower || anchorDist[row.ID] > hold {
			t.Fatalf("sticky row %s ref=%v anchor=%v", row.ID, refDist[row.ID], anchorDist[row.ID])
		}
	}
}

func TestInvalidDirectiveReferenceDoesNotSuppress(t *testing.T) {
	lib := wiredTestLibrary()
	for i, row := range lib.rows {
		lib.tags[row.ID] = energyTestTags(float32(i) / float32(len(lib.rows)-1))
	}
	delete(lib.tags, "h3")
	station := &config.Station{
		ID: "s", Name: "S", PickMode: "argmax", PickK: 8, PickTemperature: 0.5,
		PenalizeArtistVal: true, PenalizeTransition: true, PreventStyleAnchoringVal: true,
	}
	dir := &directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirUp, ReferenceID: "h3", Remaining: 4,
	}
	history := []map[string]any{{"id": "h1"}, {"id": "h2"}, {"id": "h3"}}
	pick, err := PickNextWithOptions(lib, station, rand.New(rand.NewSource(1)), history, nil, true, nil,
		&PickOptions{Directive: dir})
	if err != nil {
		t.Fatal(err)
	}
	if pick == nil {
		t.Fatal("no pick")
	}
	if pick.DirectiveApplied || pick.Reason != "Ranker" {
		t.Fatalf("invalid directive applied: reason=%q applied=%v", pick.Reason, pick.DirectiveApplied)
	}
	if !hasAxis(pick.Penalties, "year") || !hasAxis(pick.Penalties, "style anchoring") {
		t.Fatalf("normal penalties should still apply: %v", pick.Penalties)
	}
}

func TestSkipIDsMarkHistoryInMemoryOnly(t *testing.T) {
	plays := []map[string]any{
		{"id": "a", "source": "picker"},
		{"id": "b", "source": "picker"},
	}
	recent := Recent{Plays: plays}.WithSkipped(map[string]bool{"b": true})
	if IsSkipped(plays[1]) {
		t.Fatal("WithSkipped mutated the caller's entry")
	}
	if !IsSkipped(recent.Plays[1]) || IsSkipped(recent.Plays[0]) {
		t.Fatalf("marked plays = %v", recent.Plays)
	}
	if latest := recent.LatestPlay(); latest == nil || latest["id"] != "a" {
		t.Fatalf("latest play = %v", latest)
	}
	if picks := recent.RankingPicks(); len(picks) != 1 || picks[0]["id"] != "a" {
		t.Fatalf("ranking picks = %v", picks)
	}
}

func TestDirectiveSuppressesConflictingPenalties(t *testing.T) {
	lib := wiredTestLibrary()
	for i, row := range lib.rows {
		lib.tags[row.ID] = energyTestTags(float32(i) / float32(len(lib.rows)-1))
	}
	for i, id := range []string{"h1", "h2", "h3"} {
		lib.tags[id] = energyTestTags(0.4 + 0.05*float32(i))
	}
	station := &config.Station{
		ID: "s", Name: "S", PickMode: "argmax", PickK: 8, PickTemperature: 0.5,
		PenalizeArtistVal: true, PenalizeTransition: true, PreventStyleAnchoringVal: true,
	}
	dir := &directive.State{
		Kind: directive.KindEnergy, Direction: directive.DirUp, ReferenceID: "h3", Remaining: 4,
	}
	history := []map[string]any{{"id": "h1"}, {"id": "h2"}, {"id": "h3"}}
	pick, err := PickNextWithOptions(lib, station, rand.New(rand.NewSource(1)), history, nil, true, nil,
		&PickOptions{Directive: dir})
	if err != nil {
		t.Fatal(err)
	}
	if pick == nil {
		t.Fatal("no pick")
	}
	if pick.Reason != "Energy up" || !pick.DirectiveApplied {
		t.Fatalf("reason = %q applied=%v", pick.Reason, pick.DirectiveApplied)
	}
	if float64(lib.tags[pick.Track.ID][1]) <= 0.5 {
		t.Fatalf("picked energy = %v", lib.tags[pick.Track.ID][1])
	}
	if !hasAxis(pick.Penalties, "artist") {
		t.Fatalf("artist penalty label missing: %v", pick.Penalties)
	}
	for _, suppressed := range []string{"year", "transition", "style anchoring"} {
		if hasAxis(pick.Penalties, suppressed) {
			t.Fatalf("%s label should be suppressed: %v", suppressed, pick.Penalties)
		}
		if _, ok := pick.PenaltyDetail[suppressed]; ok {
			t.Fatalf("%s detail should be suppressed: %v", suppressed, pick.PenaltyDetail)
		}
	}
}

package picker

import (
	"errors"
	"math/rand"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
)

type flatScorer struct{}

func (flatScorer) Score(context [][]float32, candidates [][]float32, chunk int) ([]float32, error) {
	out := make([]float32, len(candidates))
	for i := range out {
		out[i] = 1
	}
	return out, nil
}

type failingScorer struct{}

func (failingScorer) Score(context [][]float32, candidates [][]float32, chunk int) ([]float32, error) {
	return nil, errors.New("score failed")
}

type fakeLibrary struct {
	rows      []*model.Track
	byID      map[string]*model.Track
	tags      map[string][]float32
	bpm       map[string]float64
	scale     TransitionScale
	emb       *EmbeddingsView
	scorer    Scorer
	durations map[string]int
	albums    map[string]string
	shape     Shape

	tagsErr   error
	bpmErr    error
	scaleErr  error
	embErr    error
	rankErr   error
	tracksErr error
	artistErr error
	albumErr  error
	durErr    error
}

func (f *fakeLibrary) StationRows(*config.Station) ([]*model.Track, error) {
	return f.rows, nil
}
func (f *fakeLibrary) PlayableTracks() ([]*model.Track, error) { return f.rows, nil }
func (f *fakeLibrary) ReadRecent(_ *config.Station, history []map[string]any, queued []string, _ int) Recent {
	return Recent{Plays: history, Queued: queued}
}
func (f *fakeLibrary) ShapeOf(*config.Station) (Shape, error) { return f.shape, nil }
func (f *fakeLibrary) DurationCDF(*config.Station) (DurationCDF, error) {
	return DurationCDF{}, nil
}
func (f *fakeLibrary) TransitionScale(*config.Station) (TransitionScale, error) {
	return f.scale, f.scaleErr
}
func (f *fakeLibrary) Embeddings() (*EmbeddingsView, error) { return f.emb, f.embErr }
func (f *fakeLibrary) Ranker() (Scorer, error)              { return f.scorer, f.rankErr }
func (f *fakeLibrary) Tags() (map[string][]float32, error)  { return f.tags, f.tagsErr }
func (f *fakeLibrary) BPM() (map[string]float64, error)     { return f.bpm, f.bpmErr }
func (f *fakeLibrary) TracksByIDs(ids []string) (map[string]*model.Track, error) {
	if f.tracksErr != nil {
		return nil, f.tracksErr
	}
	out := map[string]*model.Track{}
	for _, id := range ids {
		if row := f.byID[id]; row != nil {
			out[id] = row
		}
	}
	return out, nil
}
func (f *fakeLibrary) DurationOf(id string) (int, error) {
	return f.durations[id], f.durErr
}
func (f *fakeLibrary) Full(row *model.Track) *model.Track { return row }
func (f *fakeLibrary) AlbumOf(id string) (string, error)  { return f.albums[id], f.albumErr }
func (f *fakeLibrary) ArtistsByIDs(ids []string) (map[string]string, error) {
	if f.artistErr != nil {
		return nil, f.artistErr
	}
	out := map[string]string{}
	for _, id := range ids {
		if row := f.byID[id]; row != nil {
			name := row.AlbumArtist
			if name == "" {
				name = row.Artist
			}
			out[id] = name
		}
	}
	return out, nil
}

func wiredTestLibrary() *fakeLibrary {
	lib := &fakeLibrary{
		byID:      map[string]*model.Track{},
		tags:      map[string][]float32{},
		bpm:       map[string]float64{},
		scale:     testStyleAnchorScale(),
		durations: map[string]int{},
		albums:    map[string]string{},
		scorer:    flatScorer{},
		shape: Shape{
			Tracks: 60, Artists: 60, Span: 20,
			ArtistWindow: 12, TrackWindow: 48, RepeatWindow: 48,
			HalfLife: 15, TrackRepeatWindow: 96, TrackHalfLife: 29,
		},
	}
	tagVector := styleAnchorTestTags(0.5, 0.5, 0.5, 0.5)
	var ids []string
	var vectors []float32
	addEmbedding := func(id string) {
		lib.emb.Rows[id] = len(ids)
		ids = append(ids, id)
		vectors = append(vectors, 0, 0)
	}
	lib.emb = &EmbeddingsView{Rows: map[string]int{}, Width: 2}
	for i := 0; i < 3; i++ {
		id := "h" + string(rune('1'+i))
		row := &model.Track{ID: id, Title: id, Artist: "H", AlbumArtist: "H", AlbumID: "hist", Year: 2000, Duration: 200}
		lib.byID[id] = row
		lib.tags[id] = tagVector
		lib.albums[id] = row.AlbumID
		lib.durations[id] = row.Duration
		addEmbedding(id)
	}
	for i := 0; i < 60; i++ {
		id := "c" + string(rune('A'+i/26)) + string(rune('a'+i%26))
		row := &model.Track{
			ID: id, URI: "http://x/" + id, Title: id, Genre: "Test",
			Artist: "A" + id, AlbumArtist: "A" + id, AlbumID: "al" + id,
			Year: 2000, Duration: 200,
		}
		lib.rows = append(lib.rows, row)
		lib.byID[id] = row
		lib.tags[id] = tagVector
		lib.albums[id] = row.AlbumID
		lib.durations[id] = row.Duration
		addEmbedding(id)
	}
	lib.emb.IDs = ids
	lib.emb.Vectors = vectors
	return lib
}

func TestPickNextYearAlwaysOnAndStyleAnchorToggle(t *testing.T) {
	lib := wiredTestLibrary()
	history := []map[string]any{
		{"id": "h1"}, {"id": "h2"}, {"id": "h3"},
		{"id": "h1"}, {"id": "h2"}, {"id": "h3"},
	}
	base := &config.Station{ID: "s", Name: "S", PickMode: "topk", PickK: 8, PickTemperature: 0.5}

	off := *base
	off.PreventStyleAnchoringVal = false
	pick, err := PickNextWithOptions(lib, &off, rand.New(rand.NewSource(1)), history, nil, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pick.PenaltyDetail["year"] <= 0 {
		t.Fatalf("year penalty must always apply: %v", pick.PenaltyDetail)
	}
	if _, ok := pick.PenaltyDetail["style anchoring"]; ok {
		t.Fatalf("style anchoring disabled but penalized: %v", pick.PenaltyDetail)
	}
	if _, ok := pick.PenaltyDetail["genre"]; ok {
		t.Fatalf("genre penalty should be gone: %v", pick.PenaltyDetail)
	}
	if hasAxis(pick.Penalties, "style anchoring") || hasAxis(pick.Penalties, "genre") {
		t.Fatalf("unexpected labels: %v", pick.Penalties)
	}

	on := *base
	on.PreventStyleAnchoringVal = true
	pick, err = PickNextWithOptions(lib, &on, rand.New(rand.NewSource(1)), history, nil, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pick.PenaltyDetail["style anchoring"] <= 0 {
		t.Fatalf("style anchoring penalty missing: %v", pick.PenaltyDetail)
	}
	if !hasAxis(pick.Penalties, "style anchoring") || !hasAxis(pick.Penalties, "year") {
		t.Fatalf("labels = %v", pick.Penalties)
	}
}

func TestCombinedGuardrailsPreserveBaseKeep(t *testing.T) {
	rows := make([]*model.Track, 30)
	for i := range rows {
		row := &model.Track{ID: "r" + string(rune('A'+i)), Year: 2000, Duration: 200}
		if i >= 15 {
			row.Year = 2050
		}
		rows[i] = row
	}
	byID := map[string]*model.Track{}
	tagMap := map[string][]float32{}
	history := make([]string, 0, 8)
	sameTag := styleAnchorTestTags(0.5, 0.5, 0.5, 0.5)
	for i := 0; i < 8; i++ {
		id := "h" + string(rune('A'+i))
		history = append(history, id)
		byID[id] = &model.Track{ID: id, Year: 2000}
		tagMap[id] = sameTag
	}
	for _, row := range rows {
		tagMap[row.ID] = sameTag
	}
	scale := testStyleAnchorScale()
	yearSnap := ComputeYear(history, byID, YearParams{Movement: 10, Capacity: 0.1, HalfLife: 4, Window: 8})
	styleAnchorSnap := ComputeStyleAnchor(history, tagMap, nil, &scale, StyleAnchorParams{Movement: 0.4, Capacity: 0.1, HalfLife: 4, Window: 8})
	flags := make([]bool, len(history))
	keep := keepAtLeast(rows)
	filtered, yearFired := ApplyYearEscape(yearSnap, rows, flags, keep)
	if !yearFired || len(filtered) != 15 {
		t.Fatalf("year fired=%v rows=%d", yearFired, len(filtered))
	}
	final, styleFired := ApplyStyleAnchorEscape(styleAnchorSnap, filtered, flags, keep)
	if styleFired {
		t.Fatal("style anchoring guardrail should not fire when its pool fails the base keep floor")
	}
	if len(final) < keep {
		t.Fatalf("combined guardrails shrank pool below keep %d: %d", keep, len(final))
	}
}

func TestPickNextPropagatesLibraryErrors(t *testing.T) {
	history := []map[string]any{{"id": "h1"}, {"id": "h2"}, {"id": "h3"}}
	station := &config.Station{
		ID: "s", Name: "S", PickMode: "topk", PickK: 8, PickTemperature: 0.5,
		PreventStyleAnchoringVal: true,
	}
	failures := []struct {
		name string
		set  func(*fakeLibrary)
	}{
		{"tags", func(f *fakeLibrary) { f.tagsErr = errors.New("tags failed") }},
		{"bpm", func(f *fakeLibrary) { f.bpmErr = errors.New("bpm failed") }},
		{"transition scale", func(f *fakeLibrary) { f.scaleErr = errors.New("scale failed") }},
		{"tracks", func(f *fakeLibrary) { f.tracksErr = errors.New("tracks failed") }},
		{"embeddings", func(f *fakeLibrary) { f.embErr = errors.New("embeddings failed") }},
		{"ranker", func(f *fakeLibrary) { f.rankErr = errors.New("ranker failed") }},
		{"scorer", func(f *fakeLibrary) { f.scorer = failingScorer{} }},
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			lib := wiredTestLibrary()
			tc.set(lib)
			if _, err := PickNextWithOptions(lib, station, rand.New(rand.NewSource(1)), history, nil, false, nil, nil); err == nil {
				t.Fatalf("%s error was swallowed", tc.name)
			}
		})
	}
}

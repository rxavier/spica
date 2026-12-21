package picker

import (
	"math/rand"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
)

func TestTopKCandidatesDiverse(t *testing.T) {
	scores := []float32{5.0, 4.9, 4.8, 4.7, 4.6}
	rows := []*model.Track{
		{Artist: "A", AlbumArtist: "A", AlbumID: "x"},
		{Artist: "A", AlbumArtist: "A", AlbumID: "x"},
		{Artist: "A", AlbumArtist: "A", AlbumID: "y"},
		{Artist: "B", AlbumArtist: "B", AlbumID: "z"},
		{Artist: "C", AlbumArtist: "C", AlbumID: "z"},
	}
	wide := &config.Station{ID: "x", Name: "X", PickMode: "topk", PickK: 3}
	got := TopCandidates(scores, wide, rows, nil, nil)
	want := []int{0, 1, 3}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

func TestDiverseFillsWhenPlayersRunOut(t *testing.T) {
	scores := []float32{5, 4, 3, 2}
	rows := make([]*model.Track, 4)
	for i := range rows {
		rows[i] = &model.Track{Artist: "A", AlbumArtist: "A", AlbumID: "x"}
	}
	wide := &config.Station{ID: "x", Name: "X", PickMode: "topk", PickK: 3}
	got := TopCandidates(scores, wide, rows, nil, nil)
	if len(got) != 3 || got[0] != 0 || got[1] != 1 || got[2] != 2 {
		t.Fatalf("got %v", got)
	}
}

func TestArgmaxIgnoresDraw(t *testing.T) {
	scores := []float32{5, 4, 9}
	rows := []*model.Track{
		{Artist: "A", AlbumArtist: "A", AlbumID: "a1"},
		{Artist: "A", AlbumArtist: "A", AlbumID: "a2"},
		{Artist: "B", AlbumArtist: "B", AlbumID: "b1"},
	}
	best := &config.Station{ID: "x", Name: "X", PickMode: "argmax"}
	got := TopCandidates(scores, best, rows, nil, nil)
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("got %v", got)
	}
}

func TestDrawWithMinPDoesNotMutateInput(t *testing.T) {
	scores := []float32{5, 0, 4}
	top := []int{0, 2, 1}
	got := DrawWithMinP(scores, top, &config.Station{ID: "s", PickTemperature: 1}, rand.New(rand.NewSource(1)), 0.5)
	if got != 0 {
		t.Fatalf("got %d want 0", got)
	}
	want := []int{0, 2, 1}
	for i := range want {
		if top[i] != want[i] {
			t.Fatalf("top was mutated: %v", top)
		}
	}
}

func TestArtistRankTies(t *testing.T) {
	scores := []float32{5.0, 5.0, 4.0}
	rows := []*model.Track{
		{Artist: "A", AlbumArtist: "A"},
		{Artist: "A", AlbumArtist: "A"},
		{Artist: "A", AlbumArtist: "A"},
	}
	for i, want := range []int{1, 2, 3} {
		got := ArtistRank(scores, rows, i, nil)
		if got == nil || *got != want {
			t.Fatalf("index %d got %v want %d", i, got, want)
		}
	}
	empty := ArtistRank([]float32{1}, []*model.Track{{}}, 0, nil)
	if empty != nil {
		t.Fatalf("empty artist should return nil")
	}
}

func TestGuardsCurrentAndQueued(t *testing.T) {
	src := fakeGuardSource{
		artists: map[string]string{"t39": "A", "t40": "A"},
		albums:  map[string]string{"t39": "alb"},
		shape:   Shape{TrackWindow: 48, ArtistWindow: 12},
	}
	st := &config.Station{ID: "s", Name: "S"}
	recent := Recent{
		Plays: []map[string]any{
			{"id": "t1", "source": "dj"},
			{"id": "t39", "source": "dj"},
		},
		Queued: []string{"t40"},
	}
	g := GuardsFor(src, st, nil, nil, true, recent)
	if g.Allows(&model.Track{ID: "t1"}) {
		t.Fatal("recent pick must be blocked by track window")
	}
	if g.Allows(&model.Track{ID: "t39", Artist: "A", AlbumArtist: "A"}) {
		t.Fatal("on-air must be blocked")
	}
	if g.Allows(&model.Track{ID: "t40", Artist: "A", AlbumArtist: "A"}) {
		t.Fatal("queued must be blocked")
	}
	// Relaxing the windows keeps current and queued blocked.
	zero := 0
	g = GuardsFor(src, st, &zero, &zero, false, recent)
	if g.Allows(&model.Track{ID: "t39", Artist: "A"}) || g.Allows(&model.Track{ID: "t40", Artist: "A"}) {
		t.Fatal("on-air and queued never relax")
	}
}

type fakeGuardSource struct {
	artists map[string]string
	albums  map[string]string
	shape   Shape
}

func (f fakeGuardSource) ArtistsByIDs(ids []string) map[string]string { return f.artists }
func (f fakeGuardSource) AlbumOf(id string) string                    { return f.albums[id] }
func (f fakeGuardSource) ShapeOf(*config.Station) Shape               { return f.shape }

func TestYearEscapeTriggerHoldCooldown(t *testing.T) {
	ResetYearEscape("")
	defer ResetYearEscape("")
	rows := make([]*model.Track, 30)
	for i := range rows {
		year := 2020
		if i < 8 {
			year = 2000 + i%4
		}
		rows[i] = &model.Track{ID: "t" + string(rune('A'+i)), Year: year}
	}
	lookupRows := map[string]*model.Track{}
	history := make([]map[string]any, 0, 8)
	for i := 0; i < 8; i++ {
		row := rows[i]
		lookupRows[row.ID] = row
		history = append(history, map[string]any{"id": row.ID, "artist": "x", "title": "y"})
	}
	lookup := func(ids []string) map[string]*model.Track {
		out := map[string]*model.Track{}
		for _, id := range ids {
			if r := lookupRows[id]; r != nil {
				out[id] = r
			}
		}
		return out
	}
	st := &config.Station{ID: "test", Name: "Test"}
	shape := Shape{EscapeRadius: 10, EscapeLong: 6, EscapeShort: 1, EscapeCooldown: 6}
	recent := Recent{Plays: history}
	out := ApplyYearEscape(st, shape, rows, recent, lookup, true)
	if !YearEscapeFired(st.ID) {
		t.Fatal("expected escape to fire")
	}
	if len(out) == 0 {
		t.Fatal("escape emptied rows")
	}
	for _, row := range out {
		diff := EffectiveYear(row) - 2002
		if diff < 0 {
			diff = -diff
		}
		if diff <= 10 {
			t.Fatalf("row %d inside banned radius", EffectiveYear(row))
		}
	}
	out2 := ApplyYearEscape(st, shape, rows, recent, lookup, true)
	if len(out2) == 0 || YearEscapeFired(st.ID) {
		t.Fatal("held ban should filter without re-firing")
	}
	out3 := ApplyYearEscape(st, shape, rows, recent, lookup, true)
	if len(out3) != len(rows) {
		t.Fatal("cooldown should return rows unchanged")
	}
}

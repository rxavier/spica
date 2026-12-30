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
	got := TopCandidates(scores, wide, rows, nil, nil, nil)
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
	got := TopCandidates(scores, wide, rows, nil, nil, nil)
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
	got := TopCandidates(scores, best, rows, nil, nil, nil)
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
			{"id": "t1", "source": "picker"},
			{"id": "t39", "source": "picker"},
		},
		Queued: []string{"t40"},
	}
	g, err := GuardsFor(src, st, nil, nil, true, recent)
	if err != nil {
		t.Fatal(err)
	}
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
	g, err = GuardsFor(src, st, &zero, &zero, false, recent)
	if err != nil {
		t.Fatal(err)
	}
	if g.Allows(&model.Track{ID: "t39", Artist: "A"}) || g.Allows(&model.Track{ID: "t40", Artist: "A"}) {
		t.Fatal("on-air and queued never relax")
	}
}

type fakeGuardSource struct {
	artists map[string]string
	albums  map[string]string
	shape   Shape
}

func (f fakeGuardSource) ArtistsByIDs(ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		if name, ok := f.artists[id]; ok {
			out[id] = name
		}
	}
	return out, nil
}
func (f fakeGuardSource) AlbumOf(id string) (string, error) { return f.albums[id], nil }
func (f fakeGuardSource) ShapeOf(*config.Station) (Shape, error) {
	return f.shape, nil
}

func TestYearBudgetGuardrailAndLedgerHold(t *testing.T) {
	rows := make([]*model.Track, 30)
	byID := map[string]*model.Track{}
	for i := range rows {
		year := 2020 + i%5
		if i < 10 {
			year = 2000 + i%4
		}
		rows[i] = &model.Track{ID: "t" + string(rune('A'+i)), Year: year}
		byID[rows[i].ID] = rows[i]
	}
	history := make([]string, 0, 9)
	for i := 0; i < 8; i++ {
		id := "h" + string(rune('A'+i))
		byID[id] = &model.Track{ID: id, Year: 2000 + i%4}
		history = append(history, id)
	}
	params := YearParams{Movement: 10, Capacity: 1, HalfLife: 4, Window: 8}
	snap := ComputeYear(history, byID, params)
	if snap.Pressure() < 1 {
		t.Fatalf("expected exhausted year budget, got %v", snap.Pressure())
	}
	out, fired := ApplyYearEscape(snap, rows, make([]bool, len(history)), 0)
	if !fired {
		t.Fatal("expected year guardrail to fire")
	}
	if len(out) == 0 {
		t.Fatal("year guardrail emptied rows")
	}
	for _, row := range out {
		year := EffectiveYear(row)
		if year < 2015 {
			t.Fatalf("row inside recent-era radius: %d", year)
		}
	}

	// The hold is reconstructed from the ledger flag on the escape pick.
	byID["esc"] = &model.Track{ID: "esc", Year: 2025}
	heldIDs := append(append([]string{}, history...), "esc")
	flags := make([]bool, len(heldIDs))
	flags[len(flags)-1] = true
	holdSnap := ComputeYear(heldIDs, byID, params)
	out2, fired2 := ApplyYearEscape(holdSnap, rows, flags, 0)
	if fired2 || len(out2) == 0 {
		t.Fatalf("ledger hold fired=%v rows=%d", fired2, len(out2))
	}
	for _, row := range out2 {
		if EffectiveYear(row) < 2015 {
			t.Fatalf("held row inside old-era radius: %d", EffectiveYear(row))
		}
	}
}

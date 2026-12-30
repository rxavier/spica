package picker

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
)

func TestShapeCatalogArtistShare(t *testing.T) {
	rows := make([]*model.Track, 0, 10)
	for i := 0; i < 7; i++ {
		rows = append(rows, &model.Track{ID: fmt.Sprintf("a%d", i), Artist: "A", AlbumArtist: "A"})
	}
	for _, name := range []string{"B", "C", "D"} {
		rows = append(rows, &model.Track{ID: name, Artist: name, AlbumArtist: name})
	}
	shape := ShapeOf(rows)
	if shape.Artists != 4 || shape.Tracks != 10 {
		t.Fatalf("shape counts = %+v", shape)
	}
	almost(t, shape.ArtistWeight("a"), 2.8, 1e-9)
	if got := shape.ArtistSeatCount("a"); got != 3 {
		t.Fatalf("seats A = %d, want 3", got)
	}
	if got := shape.ArtistSeatCount("b"); got != 1 {
		t.Fatalf("seats B = %d, want 1", got)
	}
	if got := shape.ArtistCooldown("a", 12); got != 7 {
		t.Fatalf("cooldown A = %d, want 7", got)
	}
	if got := shape.ArtistCooldown("b", 12); got != 12 {
		t.Fatalf("cooldown B = %d, want 12", got)
	}
}

func TestCatalogArtistGuardRelaxesLargeArtistCooldown(t *testing.T) {
	shape := Shape{
		Tracks: 10, Artists: 4, ArtistWindow: 12, TrackWindow: 48,
		ArtistCounts: map[string]int{"a": 7, "b": 1, "c": 1, "d": 1},
	}
	artists := map[string]string{}
	plays := make([]map[string]any, 0, 13)
	// 12 tracked picks before the current track; A aired 8 picks ago.
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("t%d", i)
		name := "B"
		if i == 3 {
			name = "A"
		}
		artists[id] = name
		plays = append(plays, map[string]any{"id": id, "source": "picker"})
	}
	currentID := "cur"
	artists[currentID] = "D"
	plays = append(plays, map[string]any{"id": currentID, "source": "picker"})
	src := fakeGuardSource{artists: artists, shape: shape}
	recent := Recent{Plays: plays}

	plain := &config.Station{ID: "s", Name: "S"}
	g, err := GuardsFor(src, plain, nil, nil, false, recent)
	if err != nil {
		t.Fatal(err)
	}
	if g.Allows(&model.Track{ID: "new-a", AlbumArtist: "A"}) {
		t.Fatal("default guard should still block A at distance 8")
	}

	weighted := &config.Station{ID: "s", Name: "S", WeightArtistsByCatalogVal: true}
	g, err = GuardsFor(src, weighted, nil, nil, false, recent)
	if err != nil {
		t.Fatal(err)
	}
	if !g.Allows(&model.Track{ID: "new-a", AlbumArtist: "A"}) {
		t.Fatal("catalog-weighted guard should allow A past its shorter cooldown")
	}
	if g.Allows(&model.Track{ID: "new-d", AlbumArtist: "D"}) {
		t.Fatal("current track artist must stay blocked")
	}
	rotPlays := make([]map[string]any, len(plays))
	for i, e := range plays {
		rotPlays[i] = map[string]any{"id": e["id"], "source": "fallback_rotation"}
	}
	weightedRot, err := RotationGuardsFor(src, weighted, nil, nil, false, Recent{Plays: rotPlays})
	if err != nil {
		t.Fatal(err)
	}
	if !weightedRot.Allows(&model.Track{ID: "new-a", AlbumArtist: "A"}) {
		t.Fatal("catalog-weighted rotation guard should allow A past its shorter cooldown")
	}
	plainRot, err := RotationGuardsFor(src, plain, nil, nil, false, Recent{Plays: rotPlays})
	if err != nil {
		t.Fatal(err)
	}
	if plainRot.Allows(&model.Track{ID: "new-a", AlbumArtist: "A"}) {
		t.Fatal("default rotation guard should still block A at distance 8")
	}

	// Move A's airing to distance 6: still inside the shortened window (7).
	for i := 0; i < 12; i++ {
		name := "B"
		if i == 5 {
			name = "A"
		}
		artists[fmt.Sprintf("t%d", i)] = name
	}
	g, err = GuardsFor(src, weighted, nil, nil, false, recent)
	if err != nil {
		t.Fatal(err)
	}
	if g.Allows(&model.Track{ID: "new-a", AlbumArtist: "A"}) {
		t.Fatal("catalog-weighted guard should still block A inside its shortened cooldown")
	}
	weightedRot, err = RotationGuardsFor(src, weighted, nil, nil, false, Recent{Plays: rotPlays})
	if err != nil {
		t.Fatal(err)
	}
	if weightedRot.Allows(&model.Track{ID: "new-a", AlbumArtist: "A"}) {
		t.Fatal("catalog-weighted rotation guard should block A inside its shortened cooldown")
	}
}

func TestCatalogArtistSeatsAllowMultipleTracks(t *testing.T) {
	shape := Shape{
		Tracks: 10, Artists: 4, ArtistWindow: 12, TrackWindow: 48,
		ArtistCounts: map[string]int{"a": 7, "b": 1, "c": 1, "d": 1},
	}
	rows := []*model.Track{
		{ID: "a1", Artist: "A", AlbumArtist: "A", AlbumID: "a1"},
		{ID: "a2", Artist: "A", AlbumArtist: "A", AlbumID: "a2"},
		{ID: "a3", Artist: "A", AlbumArtist: "A", AlbumID: "a3"},
		{ID: "b1", Artist: "B", AlbumArtist: "B", AlbumID: "b1"},
		{ID: "c1", Artist: "C", AlbumArtist: "C", AlbumID: "c1"},
		{ID: "d1", Artist: "D", AlbumArtist: "D", AlbumID: "d1"},
	}
	scores := []float32{9, 8, 7, 5, 4, 3}
	st := &config.Station{ID: "s", PickMode: "topk", PickK: 4, WeightArtistsByCatalogVal: true}
	got := TopCandidates(scores, st, rows, nil, nil, &shape)
	aCount := 0
	for _, idx := range got {
		if rows[idx].Artist == "A" {
			aCount++
		}
	}
	if len(got) != 4 || aCount != 3 {
		t.Fatalf("weighted top candidates = %v, A count %d", got, aCount)
	}
	off := *st
	off.WeightArtistsByCatalogVal = false
	got = TopCandidates(scores, &off, rows, nil, nil, &shape)
	aCount = 0
	for _, idx := range got {
		if rows[idx].Artist == "A" {
			aCount++
		}
	}
	if aCount != 1 {
		t.Fatalf("unweighted top candidates = %v, A count %d", got, aCount)
	}
}

func TestCatalogArtistSeatsSampledWithoutDuplicates(t *testing.T) {
	shape := Shape{
		Tracks: 10, Artists: 4, ArtistWindow: 12, TrackWindow: 48,
		ArtistCounts: map[string]int{"a": 7, "b": 1, "c": 1, "d": 1},
	}
	rows := make([]*model.Track, 0, 10)
	scores := make([]float32, 0, 10)
	for i := 0; i < 7; i++ {
		rows = append(rows, &model.Track{
			ID: fmt.Sprintf("a%d", i), Artist: "A", AlbumArtist: "A",
			AlbumID: fmt.Sprintf("aa%d", i),
		})
		scores = append(scores, float32(10-i))
	}
	for i, name := range []string{"B", "C", "D"} {
		rows = append(rows, &model.Track{
			ID: name, Artist: name, AlbumArtist: name, AlbumID: "al" + name,
		})
		scores = append(scores, float32(4-i))
	}
	st := &config.Station{ID: "s", PickMode: "topk", PickK: 5, WeightArtistsByCatalogVal: true}
	rng := rand.New(rand.NewSource(7))
	got := TopCandidates(scores, st, rows, rng, nil, &shape)
	if len(got) != 5 {
		t.Fatalf("len(got) = %d, want 5: %v", len(got), got)
	}
	seen := map[int]bool{}
	albums := map[string]bool{}
	for _, idx := range got {
		if seen[idx] {
			t.Fatalf("duplicate seat index %d in %v", idx, got)
		}
		seen[idx] = true
		if album := rows[idx].AlbumID; albums[album] {
			t.Fatalf("duplicate album %q in %v", album, got)
		} else {
			albums[album] = true
		}
	}
}

func TestCatalogArtistPenaltyUsesSqrtWeight(t *testing.T) {
	almost(t, ArtistPenalty(1, RepeatWindow, 1), 1.0, 1e-9)
	almost(t, ArtistPenalty(1, RepeatWindow, 4), 0.5, 1e-9)
	almost(t, ArtistPenalty(1, RepeatWindow, 0.25), 1.0, 1e-9)
	rows := []*model.Track{{ID: "a", AlbumArtist: "Big"}, {ID: "b", AlbumArtist: "Small"}}
	counts := map[string]float64{"big": 1, "small": 1}
	pen := PenaltyForRowsWeighted(rows, counts, RepeatWindow, func(key string) float64 {
		if key == "big" {
			return 4
		}
		return 0.5
	})
	almost(t, pen[0], 0.5, 1e-9)
	almost(t, pen[1], 1.0, 1e-9)
}

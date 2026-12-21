package picker

import (
	"math"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/tags"
)

func almost(t *testing.T, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("got %.6f, want %.6f", got, want)
	}
}

func TestEraBucketsEqualPopulation(t *testing.T) {
	rows := make([]*model.Track, 0, 100)
	for i := 0; i < 100; i++ {
		rows = append(rows, &model.Track{ID: "t", Year: 2000 + i/10})
	}
	buckets := EraBucketsOf(rows, 10)
	counts := map[int]int{}
	for _, r := range rows {
		counts[buckets.Of(r.Year)]++
	}
	if len(counts) != 10 {
		t.Fatalf("got %d buckets", len(counts))
	}
	for _, n := range counts {
		if n < 9 || n > 11 {
			t.Fatalf("unbalanced bucket: %d", n)
		}
	}
}

func TestAxisPenaltyCaps(t *testing.T) {
	almost(t, AxisPenalty("genre", RepeatWindow, RepeatWindow), Cap, 1e-9)
	almost(t, AxisPenalty("year", 400, RepeatWindow), Cap, 1e-9)
	almost(t, AxisPenalty("track", 1, RepeatWindow), 2.0, 1e-9)
	almost(t, AxisPenalty("artist", 4, 80), 4.0, 1e-9)
}

func TestShapeSmall(t *testing.T) {
	rows := make([]*model.Track, 0, 20)
	years := []int{2020, 2021, 2022, 2023, 2024}
	for i := 0; i < 20; i++ {
		rows = append(rows, &model.Track{
			ID: "t", AlbumArtist: "A", Artist: "A", AlbumID: "al",
			Year: years[i%len(years)],
		})
	}
	for i := range rows {
		rows[i].AlbumArtist = string(rune('A' + i%4))
		rows[i].Artist = rows[i].AlbumArtist
		rows[i].AlbumID = string(rune('a' + i%2))
	}
	s := ShapeOf(rows)
	if s.Artists != 4 || s.ArtistWindow != 12 || s.TrackWindow != 48 || s.HalfLife != 15 ||
		s.TrackRepeatWindow != 96 || s.TrackHalfLife != 29 ||
		s.EscapeShort != 1 || s.EscapeLong != 3 || s.EscapeRadius != 2 || s.EscapeCooldown != 6 {
		t.Fatalf("unexpected shape %+v", s)
	}
}

func TestDurationCDFShortTail(t *testing.T) {
	mk := func(vals ...int) []*model.Track {
		out := make([]*model.Track, len(vals))
		for i, v := range vals {
			out[i] = &model.Track{Duration: v}
		}
		return out
	}
	shortForm := DurationCDFOf(mk(90, 100, 110, 120, 130, 140, 150, 160, 170, 180))
	longForm := DurationCDFOf(mk(140, 180, 220, 260, 300, 340, 380, 420, 460, 500))
	if shortForm.Shortness(130) != 0 {
		t.Fatal("130 should not be short in short-form")
	}
	if longForm.Shortness(140) <= 0 {
		t.Fatal("140 should be short in long-form")
	}
	all := DurationCDFOf(mk(180, 180, 180, 180, 180, 180, 180, 180, 180, 180))
	if all.Shortness(180) != 0 {
		t.Fatal("tie block must not be short")
	}
}

func TestTransitionPenaltyDeadbandAndBPM(t *testing.T) {
	rows := []*model.Track{{ID: "close"}, {ID: "far"}}
	mkTag := func(e, v float32) []float32 {
		v9 := make([]float32, len(tags.Targets))
		v9[tags.Target["energy"]] = e
		v9[tags.Target["valence"]] = v
		return v9
	}
	tagMap := map[string][]float32{
		"last":  mkTag(0.5, 0.5),
		"close": mkTag(0.55, 0.6),
		"far":   mkTag(0.9, 0.1),
	}
	scale := TransitionScale{Energy: 0.5, Valence: 0.5, Acousticness: 0.5, Danceability: 0.5, BPM: 0.5}
	p := TransitionPenalty(rows, tagMap, map[string]float64{}, &scale, []string{"last"}, 0, 0, nil)
	if p[0] != 0 {
		t.Fatalf("close should be inside deadband, got %v", p[0])
	}
	want := 8.0 * (0.4*(0.8-0.75) + 0.2*(0.8-0.75))
	almost(t, p[1], want, 1e-4)

	bpmRows := []*model.Track{{ID: "candidate"}}
	bscale := TransitionScale{Energy: 0.3, Valence: 0.32, Acousticness: 0.34, Danceability: 0.2, BPM: 0.2}
	bp := TransitionPenalty(bpmRows, map[string][]float32{}, map[string]float64{"last": 120, "candidate": 160}, &bscale, []string{"last"}, 0, 0, nil)
	almost(t, bp[0], 8.0*0.1*(math.Log2(160.0/120.0)/0.2-0.75), 0.01)
	half := TransitionPenalty(bpmRows, map[string][]float32{}, map[string]float64{"last": 120, "candidate": 240}, &bscale, []string{"last"}, 0, 0, nil)
	if half[0] != 0 {
		t.Fatalf("double time should fold, got %v", half[0])
	}
	custom := TransitionPenalty(bpmRows, map[string][]float32{}, map[string]float64{"last": 120, "candidate": 140}, &bscale, []string{"last"}, 0, 0,
		[]TransitionAxis{{Name: "bpm", Weight: 1.0}})
	almost(t, custom[0], 8.0*(math.Log2(140.0/120.0)/0.2-0.75), 0.01)
}

func TestTrackCountsWeights(t *testing.T) {
	counts := TrackCounts([]string{"old", "new"}, 1)
	if !(counts["new"] > counts["old"]) {
		t.Fatal("newer should weigh more")
	}
	almost(t, counts["old"]+counts["new"], 2.0, 1e-6)
	counts = TrackCounts([]string{"a", "b", "a"}, 1)
	almost(t, counts["a"]+counts["b"], 3.0, 1e-6)
}

func TestEnabledOrder(t *testing.T) {
	yes := true
	no := false
	off := &config.Station{PenalizeYearVal: false, PenalizeArtistVal: false}
	if got := Enabled(off); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	both := &config.Station{PenalizeGenreVal: yes, PenalizeYearVal: yes, PenalizeArtistVal: yes}
	got := Enabled(both)
	if len(got) != 3 || got[0] != "genre" || got[1] != "year" || got[2] != "artist" {
		t.Fatalf("got %v", got)
	}
	_ = no
}

func TestGenrePenaltyUsesCanonicalAliases(t *testing.T) {
	oldState := config.StateDir
	config.StateDir = t.TempDir()
	genres.ResetCache()
	t.Cleanup(func() {
		config.StateDir = oldState
		genres.ResetCache()
	})
	if err := genres.AddAlias("Nu Disco", "Electronic"); err != nil {
		t.Fatal(err)
	}
	byID := map[string]*model.Track{
		"a": {ID: "a", Genre: "Nu Disco"},
		"b": {ID: "b", Genre: "Electronic"},
		"c": {ID: "c", Genre: "Rock"},
	}
	counts := ComputeRecentCounts([]string{"a"}, byID, EraBuckets{}, 1)
	if len(counts.Genre) != 1 {
		t.Fatalf("recent genre counts = %v", counts.Genre)
	}
	rows := []*model.Track{byID["a"], byID["b"], byID["c"]}
	pen := PenaltyForRows(rows, counts, EraBuckets{}, []string{"genre"}, RepeatWindow)
	want := AxisPenalty("genre", 1, RepeatWindow)
	almost(t, pen[0], want, 1e-9)
	almost(t, pen[1], want, 1e-9)
	if pen[2] != 0 {
		t.Fatalf("unrelated genre penalized: %v", pen[2])
	}
}

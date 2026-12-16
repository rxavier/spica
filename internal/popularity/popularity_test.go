package popularity

import (
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/store"
)

func newPopularityDB(t *testing.T, tracks []model.Track, rows []store.PopularityEntry) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "index.db")
	conn, err := db.OpenDB(path, false, 5)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := store.EnsureIndexSchema(conn, path); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceTracks(conn, tracks); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplacePopularity(conn, rows); err != nil {
		t.Fatal(err)
	}
	return conn
}

func intPtr(n int) *int { return &n }

// seed returns the tracks and popularity rows for one artist with given plays.
func seed(artist string, plays []int, source string) ([]model.Track, []store.PopularityEntry) {
	prefix := artist
	tracks := make([]model.Track, 0, len(plays))
	rows := make([]store.PopularityEntry, 0, len(plays))
	for i, plays := range plays {
		id := fmt.Sprintf("%s%d", prefix, i)
		tracks = append(tracks, model.Track{
			ID: id, URI: "http://navidrome/" + id + ".flac",
			Title: fmt.Sprintf("%s %d", artist, i), Artist: artist,
			AlbumArtist: artist, Album: "Record",
		})
		rows = append(rows, store.PopularityEntry{
			TrackID: id, Playcount: plays, Users: 1, Source: source, FetchedAt: 1,
		})
	}
	return tracks, rows
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestPercentiles(t *testing.T) {
	items := []Item{{"a", 0}, {"b", 100}, {"c", 200}, {"d", 300}, {"e", 400}}
	got := Percentiles(items)
	want := map[string]float64{"a": 0, "b": 25, "c": 50, "d": 75, "e": 100}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("percentiles = %v", got)
	}
	// Ties share the average position of their group.
	tied := Percentiles([]Item{{"a", 0}, {"b", 0}, {"c", 100}, {"d", 200}, {"e", 300}, {"f", 400}})
	if !approx(tied["a"], 10.0) || !approx(tied["b"], 10.0) {
		t.Fatalf("ties = %v", tied)
	}
	single := Percentiles([]Item{{"solo", 999}})
	if single["solo"] != 50.0 {
		t.Fatalf("single = %v", single)
	}
	if got := Percentiles(nil); len(got) != 0 {
		t.Fatalf("nil = %v", got)
	}
}

func TestProfilesInsideArtistAndTies(t *testing.T) {
	tracks, rows := seed("Band", []int{0, 100, 200, 300, 400}, "listenbrainz")
	conn := newPopularityDB(t, tracks, rows)
	rank, err := Profiles(conn)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []float64{0, 25, 50, 75, 100} {
		if got := rank[fmt.Sprintf("Band%d", i)]; !approx(got, want) {
			t.Fatalf("Band%d = %v, want %v", i, got, want)
		}
	}

	tracks, rows = seed("Tied", []int{0, 0, 100, 200, 300, 400}, "listenbrainz")
	conn = newPopularityDB(t, tracks, rows)
	rank, _ = Profiles(conn)
	if !approx(rank["Tied0"], 10.0) || !approx(rank["Tied1"], 10.0) {
		t.Fatalf("tied rank = %v", rank)
	}
}

func TestProfilesGuards(t *testing.T) {
	t.Run("too few figures", func(t *testing.T) {
		tracks, rows := seed("Band", []int{0, 100, 200, 300}, "listenbrainz")
		conn := newPopularityDB(t, tracks, rows)
		rank, err := Profiles(conn)
		if err != nil || len(rank) != 0 {
			t.Fatalf("rank=%v err=%v", rank, err)
		}
	})
	t.Run("low ceiling", func(t *testing.T) {
		tracks, rows := seed("Band", []int{0, 10, 20, 30, 99}, "listenbrainz")
		conn := newPopularityDB(t, tracks, rows)
		if rank, _ := Profiles(conn); len(rank) != 0 {
			t.Fatalf("rank = %v", rank)
		}
	})
	t.Run("pile of zeros", func(t *testing.T) {
		tracks, rows := seed("Band", []int{0, 0, 0, 10, 20}, "listenbrainz")
		conn := newPopularityDB(t, tracks, rows)
		if rank, _ := Profiles(conn); len(rank) != 0 {
			t.Fatalf("rank = %v", rank)
		}
	})
	t.Run("other sources ignored", func(t *testing.T) {
		tracks, rows := seed("Band", []int{0, 100, 200, 300, 400}, "listenbrainz")
		other, otherRows := seed("Other", []int{999999}, "other")
		conn := newPopularityDB(t, append(tracks, other...), append(rows, otherRows...))
		rank, err := Profiles(conn)
		if err != nil {
			t.Fatal(err)
		}
		if !approx(rank["Band4"], 100.0) || !approx(rank["Band0"], 0.0) {
			t.Fatalf("rank = %v", rank)
		}
		if _, ok := rank["Other0"]; ok {
			t.Fatal("another source is not a popularity source")
		}
	})
}

func TestFilterRowsBandAndGuards(t *testing.T) {
	ranked, rankedRows := seed("Ranked", []int{0, 100, 200, 300, 400}, "listenbrainz")
	guarded, guardedRows := seed("Guarded", []int{0, 0, 0, 5, 9}, "listenbrainz")
	conn := newPopularityDB(t, append(ranked, guarded...), append(rankedRows, guardedRows...))
	all := append(append([]model.Track{}, ranked...), guarded...)
	rows := make([]*model.Track, len(all))
	for i := range all {
		rows[i] = &all[i]
	}
	station := &config.Station{ID: "x", Name: "X", MinPopularity: intPtr(50), MaxPopularity: intPtr(100)}
	kept := FilterRows(conn, rows, station)
	ids := map[string]bool{}
	for _, row := range kept {
		ids[row.ID] = true
	}
	want := map[string]bool{
		"Ranked2": true, "Ranked3": true, "Ranked4": true,
		"Guarded0": true, "Guarded1": true, "Guarded2": true,
		"Guarded3": true, "Guarded4": true,
	}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("kept = %v", ids)
	}
	// A band that matches nothing is ignored entirely (when no guarded artist
	// passes through and keeps the result non-empty).
	only, onlyRows := seed("Only", []int{0, 100, 200, 300, 400}, "listenbrainz")
	conn = newPopularityDB(t, only, onlyRows)
	onlyRowsP := make([]*model.Track, len(only))
	for i := range only {
		onlyRowsP[i] = &only[i]
	}
	emptyBand := &config.Station{ID: "x", Name: "X", MinPopularity: intPtr(90), MaxPopularity: intPtr(90)}
	if got := FilterRows(conn, onlyRowsP, emptyBand); len(got) != len(onlyRowsP) {
		t.Fatalf("empty band kept %d of %d", len(got), len(onlyRowsP))
	}
	// Too few figures station ignores the band too.
	tooFewTracks, tooFewRows := seed("Few", []int{0, 10, 20, 30}, "listenbrainz")
	conn = newPopularityDB(t, tooFewTracks, tooFewRows)
	few := make([]*model.Track, len(tooFewTracks))
	for i := range tooFewTracks {
		few[i] = &tooFewTracks[i]
	}
	high := &config.Station{ID: "x", Name: "X", MinPopularity: intPtr(90)}
	if got := FilterRows(conn, few, high); len(got) != len(few) {
		t.Fatalf("too few kept %d", len(got))
	}
}

func TestBand(t *testing.T) {
	cases := []struct {
		min, max *int
		want     *Limits
	}{
		{nil, nil, nil},
		{intPtr(0), intPtr(100), nil},
		{intPtr(0), nil, nil},
		{nil, intPtr(100), nil},
		{intPtr(1), nil, &Limits{1, 100}},
		{nil, intPtr(99), &Limits{0, 99}},
		{intPtr(10), intPtr(90), &Limits{10, 90}},
	}
	for _, tc := range cases {
		got := Band(&config.Station{ID: "x", Name: "X", MinPopularity: tc.min, MaxPopularity: tc.max})
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Band(%v,%v) = %#v, want %#v", tc.min, tc.max, got, tc.want)
		}
	}
	// No band or no rows returns rows unchanged.
	if got := FilterRows(nil, nil, &config.Station{ID: "x", Name: "X"}); got != nil {
		t.Fatalf("nil rows = %v", got)
	}
}

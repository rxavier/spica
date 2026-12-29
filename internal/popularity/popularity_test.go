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
	"github.com/rxavier/spica/internal/settings"
	"github.com/rxavier/spica/internal/store"
)

func isolatePopularitySettings(t *testing.T) {
	t.Helper()
	oldState := config.StateDir
	config.StateDir = t.TempDir()
	settings.ResetCache()
	t.Cleanup(func() {
		config.StateDir = oldState
		settings.ResetCache()
	})
}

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
	if err := store.EnsureEnrichmentSchema(conn); err != nil {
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
			ID: id, URI: "http://subsonic/" + id + ".flac",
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
	isolatePopularitySettings(t)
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

func TestProfilesRelativeToArtistPeak(t *testing.T) {
	isolatePopularitySettings(t)
	if _, err := settings.SetListenBrainzToken("lb-token"); err != nil {
		t.Fatal(err)
	}
	tracks, rows := seed("Band", []int{0, 100, 200, 300, 400}, "listenbrainz")
	conn := newPopularityDB(t, tracks, rows)
	if err := store.ReplaceArtistPopularity(conn, []store.ArtistPopularityEntry{{
		Artist: "Band", MBID: "band-mbid", Denominator: store.ArtistDenominatorPeak,
		Playcount: 1000, Source: "listenbrainz", FetchedAt: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	rank, err := Profiles(conn)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []float64{0, 10, 20, 30, 40} {
		if got := rank[fmt.Sprintf("Band%d", i)]; !approx(got, want) {
			t.Fatalf("Band%d = %v, want %v", i, got, want)
		}
	}

	// A single greatest-hits album keeps its tracks high even with fewer than
	// MinTracks owned: they are scored against the artist's whole catalogue.
	hitsTracks, hitsRows := seed("Hits", []int{500000, 250000, 100000}, "listenbrainz")
	conn = newPopularityDB(t, hitsTracks, hitsRows)
	if err := store.ReplaceArtistPopularity(conn, []store.ArtistPopularityEntry{{
		Artist: "Hits", MBID: "hits-mbid", Denominator: store.ArtistDenominatorPeak,
		Playcount: 1000000, Source: "listenbrainz", FetchedAt: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	rank, _ = Profiles(conn)
	for i, want := range []float64{50, 25, 10} {
		if got := rank[fmt.Sprintf("Hits%d", i)]; !approx(got, want) {
			t.Fatalf("Hits%d = %v, want %v", i, got, want)
		}
	}

	// A stale or low peak clamps instead of exceeding 100; a checked miss (zero)
	// falls back to the owned-track percentile guards.
	clampTracks, clampRows := seed("Clamp", []int{1500, 500}, "listenbrainz")
	conn = newPopularityDB(t, clampTracks, clampRows)
	if err := store.ReplaceArtistPopularity(conn, []store.ArtistPopularityEntry{{
		Artist: "Clamp", MBID: "clamp-mbid", Denominator: store.ArtistDenominatorPeak,
		Playcount: 1000, Source: "listenbrainz", FetchedAt: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	rank, _ = Profiles(conn)
	if got := rank["Clamp0"]; !approx(got, 100) {
		t.Fatalf("Clamp0 = %v, want clamp at 100", got)
	}
	if got := rank["Clamp1"]; !approx(got, 50) {
		t.Fatalf("Clamp1 = %v, want 50", got)
	}

	// Total-denominator scores use the same percentage formula without
	// collapsing into a within-owned percentile, and peak rows are ignored.
	if _, err := settings.SetListenBrainzToken(""); err != nil {
		t.Fatal(err)
	}
	totalTracks, totalRows := seed("Total", []int{0, 100, 200}, "listenbrainz")
	conn = newPopularityDB(t, totalTracks, totalRows)
	if err := store.ReplaceArtistPopularity(conn, []store.ArtistPopularityEntry{{
		Artist: "Total", MBID: "total-mbid", Denominator: store.ArtistDenominatorTotal,
		Playcount: 2000, Source: "listenbrainz", FetchedAt: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	rank, _ = Profiles(conn)
	for i, want := range []float64{0, 5, 10} {
		if got := rank[fmt.Sprintf("Total%d", i)]; !approx(got, want) {
			t.Fatalf("Total%d = %v, want %v", i, got, want)
		}
	}

	missTracks, missRows := seed("Miss", []int{0, 100, 200}, "listenbrainz")
	conn = newPopularityDB(t, missTracks, missRows)
	if err := store.ReplaceArtistPopularity(conn, []store.ArtistPopularityEntry{{
		Artist: "Miss", MBID: "", Denominator: store.ArtistDenominatorPeak,
		Playcount: 0, Source: "listenbrainz", FetchedAt: 1,
	}}); err != nil {
		t.Fatal(err)
	}
	if rank, err := Profiles(conn); err != nil || len(rank) != 0 {
		t.Fatalf("missed denominator fallback = %v, %v", rank, err)
	}
}

func TestProfilesGuards(t *testing.T) {
	isolatePopularitySettings(t)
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

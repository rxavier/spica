package rules

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/store"
)

func intPtr(n int) *int { return &n }

func isolateRules(t *testing.T) {
	t.Helper()
	oldState := config.StateDir
	oldMin := config.MinTrackS
	oldWarn := Warnf
	config.StateDir = t.TempDir()
	config.MinTrackS = 30
	Warnf = func(format string, args ...any) {}
	genres.ResetCache()
	t.Cleanup(func() {
		config.StateDir = oldState
		config.MinTrackS = oldMin
		Warnf = oldWarn
		genres.ResetCache()
	})
}

func newRulesDB(t *testing.T, tracks []model.Track) *sql.DB {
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
	return conn
}

func track(id, artist string, duration, year int) model.Track {
	return model.Track{
		ID: id, URI: "http://navidrome/" + id + ".flac", Title: "title " + id,
		Artist: artist, AlbumArtist: artist, Album: "Record", AlbumID: "al1",
		TrackNo: 1, Year: year, Duration: duration,
	}
}

func fixture() ([]model.Track, []store.LabelPair) {
	tracks := []model.Track{
		track("g", "Garnet", 200, 2000),
		track("p", "Peridot", 200, 2000),
		track("c", "Clash", 150, 2000),
		track("s", "Silence", 4, 2000),
		track("z", "Unknown Length", 0, 2000),
		track("m", "Modern", 200, 2015),
	}
	labels := []store.LabelPair{
		{TrackID: "g", Label: "Progressive Rock"},
		{TrackID: "p", Label: "Progressive Rock"},
		{TrackID: "c", Label: "Pop Rock"},
		{TrackID: "s", Label: "Pop Rock"},
		{TrackID: "z", Label: "Pop Rock"},
		{TrackID: "m", Label: "Pop Rock"},
	}
	return tracks, labels
}

func fixtureDB(t *testing.T) *sql.DB {
	t.Helper()
	tracks, labels := fixture()
	conn := newRulesDB(t, tracks)
	if err := store.InsertLabels(conn, labels, "mb"); err != nil {
		t.Fatal(err)
	}
	return conn
}

func idsOf(rows []*model.Track) map[string]bool {
	out := map[string]bool{}
	for _, row := range rows {
		out[row.ID] = true
	}
	return out
}

func sortedIDs(rows []*model.Track) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.ID)
	}
	sort.Strings(out)
	return out
}

func TestNamedArtistBeatsGenreVeto(t *testing.T) {
	isolateRules(t)
	conn := fixtureDB(t)
	st := &config.Station{
		ID: "example", Name: "Example",
		Genres: []string{"Pop Rock"}, ExcludeGenres: []string{"Progressive Rock"},
		Artists: []string{"Garnet"},
	}
	got := idsOf(RowsForStation(conn, st))
	if !got["g"] {
		t.Fatal("named artist Garnet should play despite the genre veto")
	}
	if got["p"] {
		t.Fatal("Peridot was not named and should still be vetoed")
	}
}

func TestExcludedArtistWinsOverNamedArtist(t *testing.T) {
	isolateRules(t)
	conn := fixtureDB(t)
	st := &config.Station{
		ID: "example", Name: "Example",
		Genres: []string{"Pop Rock"}, Artists: []string{"Garnet"},
		ExcludeArtists: []string{"Garnet"},
	}
	if idsOf(RowsForStation(conn, st))["g"] {
		t.Fatal("an excluded artist must win over being named")
	}
}

func TestNamedArtistStillClearsOtherRules(t *testing.T) {
	isolateRules(t)
	conn := fixtureDB(t)
	st := &config.Station{
		ID: "example", Name: "Example",
		Genres: []string{"Pop Rock"}, ExcludeGenres: []string{"Progressive Rock"},
		Artists: []string{"Garnet"}, YearFrom: intPtr(2010),
	}
	if idsOf(RowsForStation(conn, st))["g"] {
		t.Fatal("the year rule should still apply to a named artist")
	}
}

func TestGapBetweenSongsIsNotARecord(t *testing.T) {
	isolateRules(t)
	conn := fixtureDB(t)
	st := &config.Station{ID: "example", Name: "Example", Genres: []string{"Pop Rock"}}
	got := idsOf(RowsForStation(conn, st))
	if got["s"] {
		t.Fatal("four seconds of silence is not a track")
	}
	if !got["c"] {
		t.Fatal("a two-and-a-half minute song is a song")
	}
	if !got["z"] {
		t.Fatal("no duration is no data, not a veto")
	}
}

func TestGlobalDurationFloorCanBeTurnedOff(t *testing.T) {
	isolateRules(t)
	conn := fixtureDB(t)
	config.MinTrackS = 0
	st := &config.Station{ID: "example", Name: "Example", Genres: []string{"Pop Rock"}}
	if !idsOf(RowsForStation(conn, st))["s"] {
		t.Fatal("duration floor off should let the 4s track through")
	}
}

func TestArtistListReachesOutsideGenres(t *testing.T) {
	isolateRules(t)
	conn := fixtureDB(t)
	st := &config.Station{
		ID: "example", Name: "Example",
		Genres: []string{"Jazz"}, Artists: []string{"Garnet"},
	}
	got := idsOf(RowsForStation(conn, st))
	if !got["g"] {
		t.Fatal("named artist should match even outside the genre list")
	}
	if got["p"] {
		t.Fatal("Peridot is neither Jazz nor named")
	}
}

func TestDurationAndYearBounds(t *testing.T) {
	isolateRules(t)
	conn := fixtureDB(t)
	t.Run("station min duration", func(t *testing.T) {
		st := &config.Station{ID: "x", Name: "X", Genres: []string{"Pop Rock"},
			MinDuration: intPtr(160)}
		got := idsOf(RowsForStation(conn, st))
		if got["c"] || !got["z"] || !got["m"] {
			t.Fatalf("got = %v", got)
		}
	})
	t.Run("station max duration", func(t *testing.T) {
		st := &config.Station{ID: "x", Name: "X", Genres: []string{"Pop Rock"},
			MaxDuration: intPtr(180)}
		got := idsOf(RowsForStation(conn, st))
		if !got["c"] || got["m"] || !got["z"] {
			t.Fatalf("got = %v", got)
		}
	})
	t.Run("year from", func(t *testing.T) {
		st := &config.Station{ID: "x", Name: "X", Genres: []string{"Pop Rock"},
			YearFrom: intPtr(2010)}
		got := idsOf(RowsForStation(conn, st))
		if !got["m"] || got["c"] || got["z"] {
			t.Fatalf("got = %v", got)
		}
	})
	t.Run("year to", func(t *testing.T) {
		st := &config.Station{ID: "x", Name: "X", Genres: []string{"Pop Rock"},
			YearTo: intPtr(2005)}
		got := idsOf(RowsForStation(conn, st))
		if got["m"] || !got["c"] || !got["z"] {
			t.Fatalf("got = %v", got)
		}
	})
}

func TestGenreAliasFanInAndDirection(t *testing.T) {
	isolateRules(t)
	aliasFile := filepath.Join(config.StateDir, "genre-aliases.json")
	data, _ := json.Marshal(map[string]any{"aliases": []map[string]string{
		{"from": "Nu Disco", "to": "Electronic"},
	}})
	if err := os.WriteFile(aliasFile, data, 0o644); err != nil {
		t.Fatal(err)
	}
	genres.ResetCache()

	tracks := []model.Track{
		track("nd", "NuDisco Artist", 200, 2000),
		track("el", "Electronic Artist", 200, 2000),
		track("pr", "PostRock Band", 200, 2000),
	}
	conn := newRulesDB(t, tracks)
	if err := store.InsertLabels(conn, []store.LabelPair{
		{TrackID: "nd", Label: "Nu Disco"},
		{TrackID: "el", Label: "Electronic"},
		{TrackID: "pr", Label: "PostRock"},
	}, "tag"); err != nil {
		t.Fatal(err)
	}

	// A station that ticks "Electronic" catches a track stored as "Nu Disco".
	st := &config.Station{ID: "x", Name: "X", Genres: []string{"Electronic"}}
	if got := idsOf(RowsForStation(conn, st)); !got["nd"] || !got["el"] {
		t.Fatalf("Electronic -> %v", got)
	}
	// A station that ticks "Nu Disco" asks for nu disco only, not Electronic.
	st = &config.Station{ID: "x", Name: "X", Genres: []string{"Nu Disco"}}
	got := idsOf(RowsForStation(conn, st))
	if !got["nd"] || got["el"] {
		t.Fatalf("Nu Disco -> %v", got)
	}
	// Builtin spelling fixes apply on both sides.
	st = &config.Station{ID: "x", Name: "X", Genres: []string{"post-rock"}}
	if got := idsOf(RowsForStation(conn, st)); !got["pr"] {
		t.Fatalf("post-rock -> %v", got)
	}
}

func TestFallbackToWholeLibraryOnRulesMatchingNothing(t *testing.T) {
	isolateRules(t)
	conn := fixtureDB(t)
	var warnings []string
	Warnf = func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	}
	st := &config.Station{ID: "example", Name: "Example", Genres: []string{"NoSuchGenre"}}
	matcher, err := StationMatcherWith(conn, st)
	if err != nil {
		t.Fatal(err)
	}
	rows, fallback, err := StationMatchWith(conn, st, matcher)
	if err != nil {
		t.Fatal(err)
	}
	if !fallback {
		t.Fatal("fallback flag should be true")
	}
	if len(rows) != 6 {
		t.Fatalf("fallback rows = %d, want whole library 6", len(rows))
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "example") ||
		!strings.Contains(warnings[0], "match no tracks") {
		t.Fatalf("warnings = %v", warnings)
	}
}

func TestEmptyRulesFallbackFalseAndRowsKeepOrder(t *testing.T) {
	isolateRules(t)
	conn := fixtureDB(t)
	st := &config.Station{ID: "library", Name: "Library"}
	rows, fallback := StationMatch(conn, st)
	if fallback {
		t.Fatal("empty rules should not fall back")
	}
	// The 4s gap is excluded by the global floor; the rest play.
	if len(rows) != 5 {
		t.Fatalf("rows = %v", sortedIDs(rows))
	}
}

func TestPassedLabelMapIsUsed(t *testing.T) {
	isolateRules(t)
	conn := fixtureDB(t)
	st := &config.Station{ID: "x", Name: "X", Genres: []string{"Pop Rock"}}
	byTrack := map[string][]string{"g": {"Pop Rock"}}
	matcher, err := StationMatcherWith(conn, st, byTrack)
	if err != nil {
		t.Fatal(err)
	}
	g := track("g", "Garnet", 200, 2000)
	if !matcher(&g) {
		t.Fatal("matcher did not use the passed label map")
	}
	rows, fallback := StationMatch(conn, st, matcher)
	if fallback {
		t.Fatal("unexpected fallback")
	}
	if !idsOf(rows)["g"] {
		t.Fatal("passed matcher rows missing g")
	}
}

func TestStationMatchAppliesPopularityBand(t *testing.T) {
	isolateRules(t)
	tracks := make([]model.Track, 0, 5)
	labels := make([]store.LabelPair, 0, 5)
	pop := make([]store.PopularityEntry, 0, 5)
	for i, plays := range []int{0, 100, 200, 300, 400} {
		id := "r" + string(rune('0'+i))
		tracks = append(tracks, track(id, "Ranked", 200, 2000))
		labels = append(labels, store.LabelPair{TrackID: id, Label: "Pop Rock"})
		pop = append(pop, store.PopularityEntry{
			TrackID: id, Playcount: plays, Users: 1, Source: "listenbrainz", FetchedAt: 1,
		})
	}
	conn := newRulesDB(t, tracks)
	if err := store.InsertLabels(conn, labels, "mb"); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplacePopularity(conn, pop); err != nil {
		t.Fatal(err)
	}
	st := &config.Station{ID: "x", Name: "X", Genres: []string{"Pop Rock"},
		MinPopularity: intPtr(90)}
	got := sortedIDs(RowsForStation(conn, st))
	if !reflect.DeepEqual(got, []string{"r4"}) {
		t.Fatalf("rows = %v", got)
	}
}

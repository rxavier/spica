package rules

import (
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/store"
)

func ptrInt(v int) *int           { return &v }
func ptrFloat(v float64) *float64 { return &v }

func evaluate(st *config.Station, row *model.Track, data Data) Decision {
	return NewEvaluator(st, data).Decide(row)
}

func track(id, artist, albumArtist string) *model.Track {
	return &model.Track{
		ID: id, URI: "http://n/" + id, Title: id, Artist: artist,
		AlbumArtist: albumArtist, Duration: 200,
	}
}

func TestRuleSpecificity(t *testing.T) {
	tm := track("t1", "Alpha", "Alpha") // Rock
	tb := track("t2", "Beta", "Beta")   // Pop
	tbb := track("t3", "Beta", "Beta")  // Rock
	tm.Genre, tb.Genre, tbb.Genre = "Rock", "Pop", "Rock"
	data := Data{Labels: map[string][]string{
		"t1": {"Rock"},
		"t2": {"Pop"},
		"t3": {"Rock"},
	}}
	plays := func(st *config.Station, row *model.Track) Decision {
		return evaluate(st, row, data)
	}
	// No includes means the whole library.
	if !plays(&config.Station{ID: "s"}, tm).Plays || !plays(&config.Station{ID: "s"}, tb).Plays {
		t.Fatal("empty station must play whole library")
	}
	// Genre include restricts.
	st := &config.Station{ID: "s", IncludeGenres: []string{"Rock"}}
	if !plays(st, tm).Plays || plays(st, tb).Plays {
		t.Fatalf("genre include mismatch: t1=%v t2=%v", plays(st, tm), plays(st, tb))
	}
	if d := plays(st, tb); d.Reason != "no include rule matched" {
		t.Fatalf("t2 reason = %q", d.Reason)
	}
	// Same tier: exclude beats include.
	st = &config.Station{ID: "s", IncludeGenres: []string{"Rock"}, ExcludeGenres: []string{"Rock"}}
	if plays(st, tm).Plays || plays(st, tbb).Plays {
		t.Fatal("genre exclude must beat genre include")
	}
	st = &config.Station{ID: "s", IncludeArtists: []string{"Beta"}, ExcludeArtists: []string{"Beta"}}
	if plays(st, tb).Plays || plays(st, tbb).Plays {
		t.Fatal("artist exclude must beat artist include")
	}
	// Artist include beats genre exclude.
	st = &config.Station{ID: "s", IncludeArtists: []string{"Beta"}, ExcludeGenres: []string{"Rock"}}
	if !plays(st, tbb).Plays {
		t.Fatalf("artist include should beat genre exclude: %+v", plays(st, tbb))
	}
	if plays(st, tm).Plays {
		t.Fatal("alpha rock should be excluded by genre exclude")
	}
	// Artist exclude beats genre include.
	st = &config.Station{ID: "s", IncludeGenres: []string{"Rock"}, ExcludeArtists: []string{"Alpha"}}
	if plays(st, tm).Plays || !plays(st, tbb).Plays {
		t.Fatalf("artist exclude vs genre include: t1=%v t3=%v", plays(st, tm), plays(st, tbb))
	}
}

func TestArtistRulesFoldAccentsQuotesAndDashes(t *testing.T) {
	// The library view groups artists with names.NameKey. Station rules must use
	// the same folding so an artist excluded from the table matches every
	// spelling of their name in the library.
	for _, pair := range [][2]string{
		{"Fernando Ruiz Díaz", "Fernando Ruíz Díaz"},
		{"Jane’s Addiction", "Jane's Addiction"},
		{"blink‐182", "blink-182"},
	} {
		if ArtistKey(pair[0]) != ArtistKey(pair[1]) {
			t.Fatalf("ArtistKey(%q) = %q, want %q", pair[0], ArtistKey(pair[0]), ArtistKey(pair[1]))
		}
	}

	row := track("t1", "Fernando Ruíz Díaz, Laura Manzella", "Fernando Ruíz Díaz")
	st := &config.Station{ID: "s", ExcludeArtists: []string{"Fernando Ruiz Díaz"}}
	if d := evaluate(st, row, Data{}); d.Plays || d.Winner != "artist" || d.Action != "exclude" {
		t.Fatalf("accented artist spelling escaped exclude rule: %+v", d)
	}
	st = &config.Station{ID: "s", IncludeArtists: []string{"Fernando Ruiz Díaz"}}
	if d := evaluate(st, row, Data{}); !d.Plays || d.Winner != "artist" || d.Action != "include" {
		t.Fatalf("accented artist spelling missed include rule: %+v", d)
	}
}

func TestPostHocFiltersAndTrackOverrides(t *testing.T) {
	mk := func(id string, year, dur int) *model.Track {
		row := track(id, "Alpha", "Alpha")
		row.Genre = "Rock"
		row.Year = year
		row.Duration = dur
		return row
	}
	t1 := mk("t1", 1995, 200)
	t2 := mk("t2", 2010, 200)
	t3 := mk("t3", 1995, 200)
	t4 := mk("t4", 1995, 200)
	t5 := mk("t5", 1995, 200)
	unknown := &model.Track{ID: "t6", URI: "http://n/t6", Genre: "Rock"}
	short := mk("short", 1995, 10)
	short.URI = "http://n/short"

	tag := func(energy float32) []float32 {
		return []float32{0, energy, 0, 0, 0, 0}
	}
	labels := map[string][]string{}
	for _, row := range []*model.Track{t1, t2, t3, t4, t5, unknown, short} {
		labels[row.ID] = []string{"Rock"}
	}
	data := Data{
		Labels: labels,
		Pops:   map[string]float64{"t1": 80, "t2": 80, "t3": 20, "t4": 80, "t5": 80, "short": 80},
		Tags: map[string][]float32{
			"t1": tag(0.8), "t2": tag(0.8), "t3": tag(0.8),
			"t4": tag(0.8), "t5": tag(0.2),
		},
	}
	st := &config.Station{
		ID: "s", IncludeGenres: []string{"Rock"},
		YearFrom: ptrInt(1990), YearTo: ptrInt(1999),
		MinDuration: ptrInt(100), MaxDuration: ptrInt(300),
		MinPopularity: ptrFloat(20.5),
		TagRanges: map[string]config.TagRange{
			"energy": {Min: ptrFloat(0.5)},
		},
	}
	if d := evaluate(st, t1, data); !d.Plays || d.Winner != "genre" {
		t.Fatalf("t1 should play via genre include: %+v", d)
	}
	if d := evaluate(st, t2, data); d.Plays || d.Winner != "filter" || d.Reason != "year 2010 above 1999" {
		t.Fatalf("t2 year filter: %+v", d)
	}
	if d := evaluate(st, t3, data); d.Plays || d.Winner != "filter" || d.Reason != "popularity 20 below 20.5" {
		t.Fatalf("t3 popularity filter: %+v", d)
	}
	if d := evaluate(st, t4, data); !d.Plays {
		t.Fatalf("t4 unknown tags should pass: %+v", d)
	}
	if d := evaluate(st, t5, data); d.Plays || d.Winner != "filter" || d.Reason != "energy 0.20 below 0.50" {
		t.Fatalf("t5 tag filter: %+v", d)
	}
	if d := evaluate(st, unknown, data); !d.Plays {
		t.Fatalf("unknown year/duration/pop/tags should pass: %+v", d)
	}
	if d := evaluate(st, short, data); d.Plays || d.Reason != "not playable" {
		t.Fatalf("short track must be excluded: %+v", d)
	}

	// Track include override ignores rules and post-hoc filters.
	override := *st
	override.IncludeTracks = []string{"t2", "t3", "t5"}
	for _, row := range []*model.Track{t2, t3, t5} {
		if d := evaluate(&override, row, data); !d.Plays || d.Direct != "included" || d.Winner != "track" {
			t.Fatalf("track include override for %s: %+v", row.ID, d)
		}
	}
	// Track exclude override ignores rules and filters too.
	override.ExcludeTracks = []string{"t1"}
	if d := evaluate(&override, t1, data); d.Plays || d.Direct != "excluded" || d.Winner != "track" {
		t.Fatalf("track exclude override: %+v", d)
	}
	// Include track does not turn an otherwise whole-library station into a one-track station.
	whole := &config.Station{ID: "s", IncludeTracks: []string{"t1"}}
	if !evaluate(whole, t2, data).Plays {
		t.Fatal("track include override must not restrict whole library")
	}
}

func TestAlbumSpecificityAndPostHoc(t *testing.T) {
	row := track("t1", "Alpha", "Alpha")
	row.Album = "Shared"
	row.AlbumID = "alb1"
	row.Genre = "Rock"
	row.Year = 2005
	data := Data{Labels: map[string][]string{"t1": {"Rock"}}}

	// Album rules beat artist rules in both directions.
	st := &config.Station{
		ID: "s", IncludeArtists: []string{"Alpha"}, ExcludeAlbums: []string{"alb1"},
	}
	if d := evaluate(st, row, data); d.Plays || d.Winner != "album" || d.Reason != "album exclude: Alpha — Shared" {
		t.Fatalf("album exclude should beat artist include: %+v", d)
	}
	st = &config.Station{
		ID: "s", ExcludeArtists: []string{"Alpha"}, IncludeAlbums: []string{"alb1"},
	}
	if d := evaluate(st, row, data); !d.Plays || d.Winner != "album" || d.Reason != "album include: Alpha — Shared" {
		t.Fatalf("album include should beat artist exclude: %+v", d)
	}
	// Same tier: exclude beats include.
	st = &config.Station{ID: "s", IncludeAlbums: []string{"alb1"}, ExcludeAlbums: []string{"alb1"}}
	if d := evaluate(st, row, data); d.Plays || d.Winner != "album" {
		t.Fatalf("album exclude should beat album include: %+v", d)
	}
	// Track override still beats album rules.
	st = &config.Station{ID: "s", ExcludeAlbums: []string{"alb1"}, IncludeTracks: []string{"t1"}}
	if d := evaluate(st, row, data); !d.Plays || d.Direct != "included" || d.Winner != "track" {
		t.Fatalf("track include should beat album exclude: %+v", d)
	}
	// Album include is still subject to post-hoc filters.
	st = &config.Station{
		ID: "s", IncludeAlbums: []string{"alb1"}, YearFrom: ptrInt(2010),
	}
	if d := evaluate(st, row, data); d.Plays || d.Winner != "filter" || d.Reason != "year 2005 below 2010" {
		t.Fatalf("album include should respect post-hoc year: %+v", d)
	}
	// Album include applies over an artist exclude for a falsy/no explicit track.
	st = &config.Station{ID: "s", ExcludeArtists: []string{"Other"}, IncludeAlbums: []string{"alb1"}}
	if !evaluate(st, row, data).Plays {
		t.Fatal("album include should play")
	}
	// Fallback album key without an AlbumID still matches rules keyed by it.
	row2 := track("t2", "Alpha", "Alpha")
	row2.Album = "Shared"
	data.Labels["t2"] = []string{"Rock"}
	key := AlbumKey(row2)
	st = &config.Station{ID: "s", IncludeAlbums: []string{key}}
	if !evaluate(st, row2, data).Plays {
		t.Fatalf("fallback album key %q did not match", key)
	}
}

func TestStationMatchFallbackAndPlayableMatches(t *testing.T) {
	dir := t.TempDir()
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/t1", Title: "One", Artist: "A", AlbumArtist: "A", Duration: 200},
		{ID: "t2", URI: "http://n/t2", Title: "Two", Artist: "B", AlbumArtist: "B", Duration: 200},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLabels(conn, []store.LabelPair{{TrackID: "t1", Label: "Rock"}}, "tag"); err != nil {
		t.Fatal(err)
	}
	oldWarn := Warnf
	Warnf = func(string, ...any) {}
	t.Cleanup(func() { Warnf = oldWarn })

	matched, err := PlayableMatches(conn, &config.Station{ID: "s", IncludeGenres: []string{"Rock"}})
	if err != nil || len(matched) != 1 || matched[0].ID != "t1" {
		t.Fatalf("PlayableMatches = %v, %v", matched, err)
	}
	none, err := PlayableMatches(conn, &config.Station{ID: "s", IncludeGenres: []string{"None"}})
	if err != nil || len(none) != 0 {
		t.Fatalf("PlayableMatches none = %v, %v", none, err)
	}
	// Picker fallback still keeps a station with an unmatched rule on air.
	rows, fallback, err := StationMatchWith(conn, &config.Station{ID: "s", IncludeGenres: []string{"None"}})
	if err != nil || !fallback || len(rows) != 2 {
		t.Fatalf("fallback rows=%v fallback=%v err=%v", rows, fallback, err)
	}
}

func TestLoadDataPropagatesReadErrors(t *testing.T) {
	oldState := config.StateDir
	config.StateDir = t.TempDir()
	defer func() { config.StateDir = oldState }()
	conn, err := library.Connect(filepath.Join(config.StateDir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec("DROP TABLE track_popularity"); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadData(conn, map[string][]string{}); err == nil {
		t.Fatal("LoadData hid the popularity query error")
	}
}

func TestStationGenreRulesUseCanonicalMappings(t *testing.T) {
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
	row := func(id, label string) *model.Track {
		r := track(id, "Alpha", "Alpha")
		r.Genre = label
		return r
	}
	a, b, c := row("a", "Nu Disco"), row("b", "Electronic"), row("c", "Rock")
	data := Data{Labels: map[string][]string{
		"a": {"Nu Disco"}, "b": {"Electronic"}, "c": {"Rock"},
	}}
	for _, stationLabel := range []string{"Electronic", "Nu Disco"} {
		st := &config.Station{ID: "s", IncludeGenres: []string{stationLabel}}
		for _, r := range []*model.Track{a, b} {
			d := evaluate(st, r, data)
			if !d.Plays || d.Reason != "genre include: Electronic" {
				t.Fatalf("%s should match %s canonically: %+v", r.ID, stationLabel, d)
			}
		}
		if evaluate(st, c, data).Plays {
			t.Fatalf("Rock matched %s", stationLabel)
		}
	}
}

package store

import (
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/model"
)

func openIndex(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "index.db")
	conn, err := db.OpenDB(path, false, 30)
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := EnsureIndexSchema(conn, path); err != nil {
		t.Fatalf("index schema: %v", err)
	}
	if err := EnsureEnrichmentSchema(conn); err != nil {
		t.Fatalf("enrichment schema: %v", err)
	}
	if err := EnsureJobSchema(conn); err != nil {
		t.Fatalf("job schema: %v", err)
	}
	return conn
}

func openAnalysis(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "analysis.db")
	conn, err := db.OpenStore(path, true, false, 30, EnsureFeatureSchema)
	if err != nil {
		t.Fatalf("open analysis: %v", err)
	}
	if conn == nil {
		t.Fatal("analysis store was not created")
	}
	t.Cleanup(func() { conn.Close() })
	if err := EnsureFeatureSchema(conn); err != nil {
		t.Fatalf("feature schema again: %v", err)
	}
	return conn
}

func fp(v float64) *float64 { return &v }

func tableColumns(t *testing.T, conn *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := conn.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		t.Fatalf("table_info %s: %v", table, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var (
			cid, notnull, pk int
			name, typ        string
			dflt             sql.NullString
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		out[name] = true
	}
	return out
}

func tableExists(t *testing.T, conn *sql.DB, name string) bool {
	t.Helper()
	var found string
	err := conn.QueryRow(
		"SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&found)
	if err == sql.ErrNoRows {
		return false
	}
	if err != nil {
		t.Fatalf("sqlite_master: %v", err)
	}
	return found == name
}

func TestEnsureIndexSchemaAndMigrations(t *testing.T) {
	// A pre-API index has a filesystem path instead of uri; its track tables are
	// dropped and recreated rather than migrated.
	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	conn, err := db.OpenDB(legacyPath, false, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, stmt := range []string{
		"CREATE TABLE tracks (id TEXT PRIMARY KEY, path TEXT, title TEXT)",
		"INSERT INTO tracks (id, path, title) VALUES ('old', '/music/a.flac', 'Old')",
		"CREATE TABLE track_genres (track_id TEXT NOT NULL, label TEXT NOT NULL, source TEXT NOT NULL DEFAULT 'tag', PRIMARY KEY (track_id, label))",
		"CREATE TABLE track_raw_genres (track_id TEXT NOT NULL, raw TEXT NOT NULL, PRIMARY KEY (track_id, raw))",
		"INSERT INTO track_genres (track_id, label) VALUES ('old', 'Rock')",
		"INSERT INTO track_raw_genres (track_id, raw) VALUES ('old', 'rock')",
	} {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := EnsureIndexSchema(conn, legacyPath); err != nil {
		t.Fatalf("ensure legacy: %v", err)
	}
	cols := tableColumns(t, conn, "tracks")
	for _, want := range []string{
		"id", "uri", "title", "artist", "album", "album_id", "track_no", "year",
		"genre", "duration", "fetched_at", "mbz_album", "mbz_recording", "mbz_year",
		"artist_id", "album_artist", "album_artist_id", "album_artist_key",
		"replaygain_gain", "replaygain_peak", "suffix",
	} {
		if !cols[want] {
			t.Errorf("legacy tracks missing column %q", want)
		}
	}
	var count int
	if err := conn.QueryRow("SELECT count(*) FROM tracks").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("old tracks shape should be dropped, got %d rows", count)
	}
	for _, table := range []string{
		"tracks", "track_genres", "track_raw_genres", "track_popularity",
		"track_genre_veto", "mb_artist_genres", "album_art", "index_meta",
	} {
		if !tableExists(t, conn, table) {
			t.Errorf("missing table %s", table)
		}
	}
	for _, idx := range []string{
		"tracks_genre", "tracks_year", "tracks_artist", "tracks_album_artist",
		"tracks_album_artist_key", "tracks_album_id", "track_genres_label",
	} {
		var found string
		err := conn.QueryRow(
			"SELECT name FROM sqlite_master WHERE type='index' AND name=?", idx).Scan(&found)
		if err != nil {
			t.Errorf("missing index %s: %v", idx, err)
		}
	}

	// An index that already has uri but lacks later columns gets them in place,
	// preserving the rows.
	migratePath := filepath.Join(t.TempDir(), "migrate.db")
	conn2, err := db.OpenDB(migratePath, false, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	if _, err := conn2.Exec(`CREATE TABLE tracks (
		id TEXT PRIMARY KEY, uri TEXT NOT NULL, title TEXT, artist TEXT, album TEXT,
		album_id TEXT, track_no INTEGER DEFAULT 0, year INTEGER DEFAULT 0,
		genre TEXT DEFAULT '', duration INTEGER DEFAULT 0, fetched_at INTEGER,
		mbz_album TEXT DEFAULT '', mbz_recording TEXT DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn2.Exec(
		"INSERT INTO tracks (id, uri, title, artist, album, album_id) VALUES ('keep', 'u', 'Title', 'Artist', 'Album', 'alb')"); err != nil {
		t.Fatal(err)
	}
	if err := EnsureIndexSchema(conn2, migratePath); err != nil {
		t.Fatalf("migrate uri schema: %v", err)
	}
	cols = tableColumns(t, conn2, "tracks")
	for _, want := range []string{
		"artist_id", "album_artist", "album_artist_id", "album_artist_key",
		"replaygain_gain", "replaygain_peak", "mbz_year", "suffix",
	} {
		if !cols[want] {
			t.Errorf("migrated tracks missing column %q", want)
		}
	}
	var title string
	if err := conn2.QueryRow("SELECT title FROM tracks WHERE id = 'keep'").Scan(&title); err != nil {
		t.Fatalf("migrated row lost: %v", err)
	}
	if title != "Title" {
		t.Errorf("title = %q", title)
	}
	// The same path is remembered as migrated; a no-path call always runs.
	if err := EnsureIndexSchema(conn2, migratePath); err != nil {
		t.Fatalf("repeat ensure: %v", err)
	}
	inMemory := filepath.Join(t.TempDir(), "fresh.db")
	conn3, err := db.OpenDB(inMemory, false, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer conn3.Close()
	if err := EnsureIndexSchema(conn3, ""); err != nil {
		t.Fatalf("fresh schema: %v", err)
	}
	if !tableExists(t, conn3, "tracks") {
		t.Fatal("fresh schema missing tracks")
	}
}

func TestEnsureIndexSchemaRecreatedFileIsMigrated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recreated.db")
	conn, err := db.OpenDB(path, false, 30)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureIndexSchema(conn, path); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(path + suffix)
	}

	recreated, err := db.OpenDB(path, false, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer recreated.Close()
	if _, err := recreated.Exec(`CREATE TABLE tracks (
		id TEXT PRIMARY KEY, uri TEXT NOT NULL, title TEXT, artist TEXT, album TEXT,
		album_id TEXT, track_no INTEGER DEFAULT 0, year INTEGER DEFAULT 0,
		genre TEXT DEFAULT '', duration INTEGER DEFAULT 0, fetched_at INTEGER,
		mbz_album TEXT DEFAULT '', mbz_recording TEXT DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureIndexSchema(recreated, path); err != nil {
		t.Fatal(err)
	}
	cols := tableColumns(t, recreated, "tracks")
	for _, want := range []string{"suffix", "replaygain_gain", "artist_id"} {
		if !cols[want] {
			t.Errorf("recreated database was not migrated: missing %q", want)
		}
	}
}

func sampleTrack(id string) model.Track {
	return model.Track{
		ID:             id,
		URI:            "http://nav/rest/stream?id=" + id,
		Title:          "Title " + id,
		Artist:         "Credit " + id,
		Album:          "Album " + id,
		AlbumID:        "alb-" + id,
		TrackNo:        1,
		Year:           2000,
		Genre:          "Rock",
		Duration:       180,
		FetchedAt:      1000,
		MbzAlbum:       "rel-" + id,
		MbzRecording:   "rec-" + id,
		ArtistID:       "art-" + id,
		AlbumArtist:    "Artist " + id,
		AlbumArtistID:  "aa-" + id,
		AlbumArtistKey: "artist " + id,
		ReplayGainGain: fp(-5.5),
		ReplayGainPeak: fp(0.9),
		Suffix:         "flac",
	}
}

func TestReplaceProjectionsAndMeta(t *testing.T) {
	conn := openIndex(t)
	t1 := sampleTrack("t1")
	t2 := sampleTrack("t2")
	t2.ReplayGainGain = nil
	t2.ReplayGainPeak = nil
	if err := ReplaceTracks(conn, []model.Track{t1, t2}); err != nil {
		t.Fatal(err)
	}
	got, err := TrackByID(conn, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Title != "Title t1" || got.AlbumArtist != "Artist t1" ||
		got.AlbumArtistKey != "artist t1" || got.Suffix != "flac" ||
		got.ReplayGainGain == nil || *got.ReplayGainGain != -5.5 ||
		got.ReplayGainPeak == nil || *got.ReplayGainPeak != 0.9 {
		t.Fatalf("unexpected t1: %+v", got)
	}
	got2, err := TrackByID(conn, "t2")
	if err != nil {
		t.Fatal(err)
	}
	if got2 == nil || got2.ReplayGainGain != nil || got2.ReplayGainPeak != nil {
		t.Fatalf("nil replaygain not preserved: %+v", got2)
	}

	if _, err := conn.Exec("UPDATE tracks SET mbz_year = 1999 WHERE id = 't1'"); err != nil {
		t.Fatal(err)
	}
	t3 := sampleTrack("t3")
	if err := ReplaceTracks(conn, []model.Track{t1, t3}); err != nil {
		t.Fatal(err)
	}
	// t1 survives with its fetched year; t2 left the projection.
	got, _ = TrackByID(conn, "t1")
	if got == nil || got.MbzYear != 1999 {
		t.Fatalf("mbz_year not preserved: %+v", got)
	}
	got2, _ = TrackByID(conn, "t2")
	if got2 != nil {
		t.Fatal("t2 should have been removed by replace")
	}

	// File labels replace only file-derived sources; provider rows survive.
	if err := ReplaceFileLabels(conn, []GenreLabel{
		{"t1", "Rock", "tag"},
		{"t1", "Electronic", "external"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceFileLabels(conn, []GenreLabel{
		{"t3", "Jazz", "tag"},
	}); err != nil {
		t.Fatal(err)
	}
	labels, err := LabelsByTrack(conn)
	if err != nil {
		t.Fatal(err)
	}
	if len(labels["t1"]) != 1 || labels["t1"][0] != "Electronic" {
		t.Fatalf("t1 labels = %v", labels["t1"])
	}
	if len(labels["t3"]) != 1 || labels["t3"][0] != "Jazz" {
		t.Fatalf("t3 labels = %v", labels["t3"])
	}

	if err := ReplaceAlbumArt(conn, []AlbumArtEntry{{"alb-t1", "cov-1"}}); err != nil {
		t.Fatal(err)
	}
	cover, err := AlbumCover(conn, "alb-t1")
	if err != nil || cover == nil || *cover != "cov-1" {
		t.Fatalf("cover = %v, err = %v", cover, err)
	}
	missing, err := AlbumCover(conn, "alb-none")
	if err != nil || missing != nil {
		t.Fatalf("missing cover = %v, err = %v", missing, err)
	}
	covers, err := AlbumCovers(conn, []string{"alb-t1", "", "alb-none"})
	if err != nil || len(covers) != 1 || covers[0].CoverID != "cov-1" {
		t.Fatalf("covers = %v, err = %v", covers, err)
	}
	if err := ReplaceAlbumArt(conn, []AlbumArtEntry{{"alb-t3", "cov-3"}}); err != nil {
		t.Fatal(err)
	}
	cover, _ = AlbumCover(conn, "alb-t1")
	if cover != nil {
		t.Fatal("old album art should be replaced")
	}
	if err := ReplaceRawGenres(conn, []RawGenre{{"t1", "post-rock"}, {"t1", "Post Rock"}, {"t3", "jazz"}}); err != nil {
		t.Fatal(err)
	}
	raw, err := RawGenreCounts(conn)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 3 {
		t.Fatalf("raw counts = %v", raw)
	}

	if v, err := Meta(conn, "digest", "none"); err != nil || v != "none" {
		t.Fatalf("default meta = %q, %v", v, err)
	}
	if err := SetMeta(conn, "digest", "abc"); err != nil {
		t.Fatal(err)
	}
	if err := SetMeta(conn, "digest", "def"); err != nil {
		t.Fatal(err)
	}
	if v, err := Meta(conn, "digest", "none"); err != nil || v != "def" {
		t.Fatalf("meta = %q, %v", v, err)
	}

	// Orphan pruning clears track-keyed side rows for tracks that left.
	if err := ReplaceFileLabels(conn, []GenreLabel{{"gone", "Rock", "external"}}); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceRawGenres(conn, []RawGenre{{"t1", "rock"}, {"gone", "rock"}}); err != nil {
		t.Fatal(err)
	}
	if err := ReplacePopularity(conn, []PopularityEntry{
		{TrackID: "gone", Playcount: 1, Users: 1, Source: "listenbrainz", FetchedAt: 1},
		{TrackID: "t1", Playcount: 2, Users: 2, Source: "listenbrainz", FetchedAt: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceArtistPopularity(conn, []ArtistPopularityEntry{
		{Artist: "Gone Artist", Playcount: 2, Source: "listenbrainz", FetchedAt: 1},
		{Artist: "Artist t1", Playcount: 3, Source: "listenbrainz", FetchedAt: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := VetoLabels(conn, []LabelPair{{"gone", "Rock"}, {"t1", "Jazz"}}); err != nil {
		t.Fatal(err)
	}
	counts, err := DeleteOrphanTrackRows(conn)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"track_genres", "track_raw_genres", "track_popularity", "track_genre_veto", "artist_popularity"} {
		if counts[table] != 1 {
			t.Errorf("%s orphan count = %d, want 1", table, counts[table])
		}
	}
	peaks, _ := ArtistPopularity(conn, ArtistDenominatorTotal)
	if len(peaks) != 1 || peaks["Artist t1"].Playcount != 3 || peaks["Artist t1"].Denominator != ArtistDenominatorTotal {
		t.Fatalf("artist peaks after prune = %v", peaks)
	}
	vetoes, _ := Vetoes(conn)
	if len(vetoes) != 1 || vetoes[0].TrackID != "t1" {
		t.Fatalf("vetoes after prune = %v", vetoes)
	}
}

func TestTrackQueries(t *testing.T) {
	conn := openIndex(t)
	mk := func(id, uri, albumArtist, artist, album, albumID string, fetched int64, year int, mbzAlbum, mbzRecording, artistID, albumArtistID string) model.Track {
		return model.Track{
			ID: id, URI: uri, Title: "Title " + id, Artist: artist,
			Album: album, AlbumID: albumID, TrackNo: 1, Year: year, Genre: "",
			Duration: 100, FetchedAt: fetched, MbzAlbum: mbzAlbum,
			MbzRecording: mbzRecording, ArtistID: artistID,
			AlbumArtist: albumArtist, AlbumArtistID: albumArtistID,
			AlbumArtistKey: albumArtist, Suffix: "mp3",
		}
	}
	tracks := []model.Track{
		mk("t1", "u1", "Artist A", "Credit A", "Album 1", "alb1", 300, 2000, "rel1", "rec1", "art1", "aa1"),
		mk("t2", "u2", "Artist B", "Artist B", "Album 2", "alb2", 200, 2010, "rel2", "rec2", "art2", ""),
		mk("t3", "", "Artist C", "Artist C", "", "alb3", 100, 0, "", "", "art3", ""),
	}
	if err := ReplaceTracks(conn, tracks); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("UPDATE tracks SET mbz_year = 1999 WHERE id = 't1'"); err != nil {
		t.Fatal(err)
	}

	got, err := TrackByID(conn, "t1")
	if err != nil || got == nil || got.MbzYear != 1999 || got.Duration != 100 || got.Suffix != "mp3" {
		t.Fatalf("TrackByID = %+v, %v", got, err)
	}
	if got, err := TrackByID(conn, ""); err != nil || got != nil {
		t.Fatalf("empty id = %+v, %v", got, err)
	}
	if got, err := TrackByID(conn, "missing"); err != nil || got != nil {
		t.Fatalf("missing id = %+v, %v", got, err)
	}
	if d, err := TrackDurationByID(conn, "t1"); err != nil || d != 100 {
		t.Fatalf("duration = %d, %v", d, err)
	}
	if d, err := TrackDurationByID(conn, "missing"); err != nil || d != 0 {
		t.Fatalf("missing duration = %d, %v", d, err)
	}
	many, err := TracksByIDs(conn, []string{"t1", "", "t3", "missing"})
	if err != nil || len(many) != 2 {
		t.Fatalf("TracksByIDs = %d, %v", len(many), err)
	}
	empty, err := TracksByIDs(conn, []string{""})
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty ids = %v, %v", empty, err)
	}

	// t1 already has a year; only t2 and t3 are filled.
	n, err := SetMBZYears(conn, []string{"t1", "t2", "t3"}, 1980)
	if err != nil || n != 2 {
		t.Fatalf("SetMBZYears = %d, %v", n, err)
	}
	n, err = SetMBZYears(conn, []string{"t2"}, 1990)
	if err != nil || n != 0 {
		t.Fatalf("second SetMBZYears = %d, %v", n, err)
	}
	if _, err := conn.Exec("UPDATE tracks SET mbz_year = 0, year = 2010 WHERE id = 't2'"); err != nil {
		t.Fatal(err)
	}
	years, err := YearsByIDs(conn, []string{"t1", "t2", "t3", ""})
	if err != nil {
		t.Fatal(err)
	}
	if years["t1"] != 1999 || years["t2"] != 2010 || years["t3"] != 1980 {
		t.Fatalf("years = %v", years)
	}
	if _, err := conn.Exec("UPDATE tracks SET mbz_year = 0 WHERE id = 't3'"); err != nil {
		t.Fatal(err)
	}

	yc, err := YearCounts(conn)
	if err != nil {
		t.Fatal(err)
	}
	if yc.Total != 2 || yc.First != 1 || yc.Fallback != 1 || yc.Unknown != 0 {
		t.Fatalf("year counts = %+v", yc)
	}
	ids, err := PlayableIDs(conn)
	if err != nil || len(ids) != 2 {
		t.Fatalf("playable ids = %v, %v", ids, err)
	}
	if _, ok := ids["t3"]; ok {
		t.Fatal("t3 is not playable")
	}
	rows, err := PlayableRows(conn)
	if err != nil || len(rows) != 2 || rows[0].ID != "t1" || rows[1].ID != "t2" {
		t.Fatalf("playable rows = %+v, %v", rows, err)
	}
	if size, _ := LibrarySize(conn, true); size != 2 {
		t.Fatalf("playable size = %d", size)
	}
	if size, _ := LibrarySize(conn, false); size != 3 {
		t.Fatalf("library size = %d", size)
	}
	all, err := AllForIndex(conn)
	if err != nil || len(all) != 3 {
		t.Fatalf("all for index = %v, %v", all, err)
	}
	playable, err := PlayableTracks(conn)
	if err != nil || len(playable) != 2 {
		t.Fatalf("playable tracks = %d, %v", len(playable), err)
	}

	untagged, err := UntaggedTracks(conn)
	if err != nil || len(untagged) != 2 {
		t.Fatalf("untagged = %+v, %v", untagged, err)
	}
	if err := InsertLabels(conn, []LabelPair{{"t1", "Rock"}}, "tag"); err != nil {
		t.Fatal(err)
	}
	untagged, err = UntaggedTracks(conn)
	if err != nil || len(untagged) != 1 || untagged[0].ID != "t2" {
		t.Fatalf("untagged after insert = %+v, %v", untagged, err)
	}
	if count, err := UntaggedCount(conn); err != nil || count != 2 {
		t.Fatalf("untagged count = %d, %v", count, err)
	}
	artistLabels, err := ArtistLabels(conn)
	if err != nil || len(artistLabels) != 1 || artistLabels[0].Artist != "Artist A" || artistLabels[0].Count != 1 {
		t.Fatalf("artist labels = %+v, %v", artistLabels, err)
	}

	if name, err := AlbumName(conn, "alb1"); err != nil || name != "Album 1" {
		t.Fatalf("album name = %q, %v", name, err)
	}
	if name, err := AlbumName(conn, "nope"); err != nil || name != "" {
		t.Fatalf("missing album name = %q, %v", name, err)
	}
	if err := ReplaceAlbumArt(conn, []AlbumArtEntry{{"alb1", "cov1"}, {"alb2", "cov2"}}); err != nil {
		t.Fatal(err)
	}

	recArtists, err := RecordArtists(conn)
	if err != nil || len(recArtists) != 3 {
		t.Fatalf("record artists = %+v, %v", recArtists, err)
	}
	foundA := false
	for _, r := range recArtists {
		if r.ID == "t1" && r.Artist == "Artist A" {
			foundA = true
		}
	}
	if !foundA {
		t.Fatalf("record artist did not prefer album artist: %+v", recArtists)
	}
	counts, err := RecordArtistCounts(conn)
	if err != nil || len(counts) != 3 {
		t.Fatalf("artist counts = %+v, %v", counts, err)
	}
	albums, err := RecordArtistAlbums(conn)
	if err != nil || len(albums) != 2 {
		t.Fatalf("artist albums = %+v, %v", albums, err)
	}

	// Popularity: t1 is stored, t2 still missing, t3 has no recording MBID.
	if err := ReplacePopularity(conn, []PopularityEntry{
		{TrackID: "t1", Playcount: 42, Users: 5, Source: "listenbrainz", FetchedAt: 10},
		{TrackID: "t3", Playcount: 7, Users: 1, Source: "lastfm", FetchedAt: 10},
	}); err != nil {
		t.Fatal(err)
	}
	missingPop, err := TracksMissingPopularity(conn)
	if err != nil || len(missingPop) != 1 || missingPop[0].ID != "t2" {
		t.Fatalf("missing popularity = %+v, %v", missingPop, err)
	}
	lb, err := ListenBrainzPopularity(conn)
	if err != nil || len(lb) != 1 || lb[0].ID != "t1" || lb[0].Playcount != 42 {
		t.Fatalf("listenbrainz popularity = %+v, %v", lb, err)
	}

	missingMBID, err := ArtistsMissingMBID(conn)
	if err != nil || len(missingMBID) != 3 {
		t.Fatalf("missing mbid = %+v, %v", missingMBID, err)
	}
	if err := RememberMBID(conn, "Artist A", "mbid-a", "test", 1); err != nil {
		t.Fatal(err)
	}
	missingMBID, err = ArtistsMissingMBID(conn)
	if err != nil || len(missingMBID) != 2 {
		t.Fatalf("missing mbid after cache = %+v, %v", missingMBID, err)
	}
	foundB := false
	for _, row := range missingMBID {
		if row.Artist == "Artist B" && row.ArtistID == "art2" {
			foundB = true
		}
		if row.Artist == "Artist A" {
			t.Fatal("cached artist still missing mbid")
		}
	}
	if !foundB {
		t.Fatalf("Artist B missing from %+v", missingMBID)
	}
	withAlbum, err := ArtistsMissingMBIDWithAlbum(conn)
	if err != nil || len(withAlbum) != 1 || withAlbum[0].Artist != "Artist B" || withAlbum[0].Album != "rel2" {
		t.Fatalf("missing mbid with album = %+v, %v", withAlbum, err)
	}
}

func TestFeatureStore(t *testing.T) {
	conn := openAnalysis(t)
	for _, table := range []string{
		"feature_dims", "track_features", "track_embeddings", "analysis_skips", "track_tags",
	} {
		if !tableExists(t, conn, table) {
			t.Errorf("missing analysis table %s", table)
		}
	}
	file, err := StoreFile(conn)
	if err != nil || filepath.Base(file) != "analysis.db" {
		t.Fatalf("store file = %q, %v", file, err)
	}

	if names, err := Dims(conn, "low"); err != nil || len(names) != 0 {
		t.Fatalf("initial dims = %v, %v", names, err)
	}
	if err := SetDims(conn, "low", []string{"a", "b", "c"}); err != nil {
		t.Fatal(err)
	}
	if err := SetDims(conn, "vec", []string{"v1", "v2"}); err != nil {
		t.Fatal(err)
	}
	names, err := Dims(conn, "low")
	if err != nil || len(names) != 3 || names[0] != "a" || names[2] != "c" {
		t.Fatalf("dims low = %v, %v", names, err)
	}
	vecNames, err := Dims(conn, "vec")
	if err != nil || len(vecNames) != 2 || vecNames[1] != "v2" {
		t.Fatalf("dims vec = %v, %v", vecNames, err)
	}
	// Dims are read from the table each call (no connection-keyed cache to leak).
	if _, err := conn.Exec("DELETE FROM feature_dims WHERE kind = 'low'"); err != nil {
		t.Fatal(err)
	}
	cached, err := Dims(conn, "low")
	if err != nil || len(cached) != 0 {
		t.Fatalf("dims after delete = %v, %v", cached, err)
	}
	if err := SetDims(conn, "low", []string{"x", "y"}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Dims(conn, "low")
	if err != nil || len(reloaded) != 2 || reloaded[0] != "x" {
		t.Fatalf("reloaded dims = %v, %v", reloaded, err)
	}

	f1 := Feature{
		TrackID: "t1", AudioMD5: "md5-1", Extractor: "ext-1", Version: "v1",
		Lowlevel: []byte{1, 2, 3, 4}, Vectors: []byte{5, 6},
		ReplayGain: fp(-3.2), Year: 2000, AnalyzedAt: 123,
	}
	f2 := Feature{
		TrackID: "t2", AudioMD5: "md5-2", Extractor: "ext-1", Version: "v1",
		Lowlevel: []byte{7, 8}, Vectors: []byte{9, 10}, Year: 2001, AnalyzedAt: 124,
	}
	f3 := Feature{
		TrackID: "t3", AudioMD5: "md5-3", Extractor: "ext-1", Version: "v2",
		Lowlevel: []byte{11}, Vectors: []byte{12}, Year: 2002, AnalyzedAt: 125,
	}
	for _, f := range []Feature{f1, f2, f3} {
		if err := InsertFeature(conn, f); err != nil {
			t.Fatal(err)
		}
	}
	got, err := FeatureRow(conn, "t1")
	if err != nil || got == nil || string(got.Lowlevel) != string(f1.Lowlevel) ||
		string(got.Vectors) != string(f1.Vectors) || got.ReplayGain == nil ||
		*got.ReplayGain != -3.2 || got.Year != 2000 || got.AnalyzedAt != 123 {
		t.Fatalf("feature row = %+v, %v", got, err)
	}
	if got, err := FeatureRow(conn, "missing"); err != nil || got != nil {
		t.Fatalf("missing feature = %+v, %v", got, err)
	}
	if byMD5, err := RowForMD5(conn, "md5-1", "v1"); err != nil || byMD5 == nil || byMD5.TrackID != "t1" {
		t.Fatalf("row for md5 = %+v, %v", byMD5, err)
	}
	if byMD5, err := RowForMD5(conn, "md5-1", "v2"); err != nil || byMD5 != nil {
		t.Fatalf("wrong version md5 = %+v, %v", byMD5, err)
	}
	featureIDs, err := FeatureIDs(conn, "v1")
	if err != nil || len(featureIDs) != 2 {
		t.Fatalf("feature ids = %v, %v", featureIDs, err)
	}
	if err := InsertSkip(conn, SkipEntry{TrackID: "t9", Version: "v1", Reason: "silent", SkippedAt: 55}); err != nil {
		t.Fatal(err)
	}
	skipIDs, err := SkipIDs(conn, "v1")
	if err != nil || len(skipIDs) != 1 {
		t.Fatalf("skip ids = %v, %v", skipIDs, err)
	}
	rows, err := FeatureRows(conn, "v1")
	if err != nil || len(rows) != 2 {
		t.Fatalf("feature rows = %d, %v", len(rows), err)
	}
	years, err := FeatureYears(conn, "v1")
	if err != nil || len(years) != 2 {
		t.Fatalf("feature years = %+v, %v", years, err)
	}
	if err := SetYears(conn, []FeatureYear{{TrackID: "t2", Year: 2011}}); err != nil {
		t.Fatal(err)
	}
	if err := SetYears(conn, nil); err != nil {
		t.Fatal(err)
	}
	got2, _ := FeatureRow(conn, "t2")
	if got2.Year != 2011 {
		t.Fatalf("year update = %d", got2.Year)
	}

	gains, err := ReplayGains(conn)
	if err != nil || gains["t1"] == nil || *gains["t1"] != -3.2 || gains["t2"] != nil {
		t.Fatalf("replay gains = %v, %v", gains, err)
	}

	// t1 is current; t2's embedding is for the old year.
	if err := InsertEmbedding(conn, EmbeddingEntry{TrackID: "t1", Model: "m1", Year: 2000, Vector: []byte{1, 2}, UpdatedAt: 10}); err != nil {
		t.Fatal(err)
	}
	if err := InsertEmbedding(conn, EmbeddingEntry{TrackID: "t2", Model: "m1", Year: 2001, Vector: []byte{3, 4}, UpdatedAt: 11}); err != nil {
		t.Fatal(err)
	}
	if count, err := CountEmbeddingTodo(conn, "m1", "v1"); err != nil || count != 1 {
		t.Fatalf("embedding todo count = %d, %v", count, err)
	}
	todo, err := EmbeddingTodo(conn, "m1", "v1")
	if err != nil || len(todo) != 1 || todo[0].TrackID != "t2" || todo[0].Year != 2011 ||
		string(todo[0].Lowlevel) != string(f2.Lowlevel) {
		t.Fatalf("embedding todo = %+v, %v", todo, err)
	}
	if err := InsertEmbedding(conn, EmbeddingEntry{TrackID: "t2", Model: "m1", Year: 2011, Vector: []byte{3, 4}, UpdatedAt: 12}); err != nil {
		t.Fatal(err)
	}
	if count, err := CountEmbeddingTodo(conn, "m1", "v1"); err != nil || count != 0 {
		t.Fatalf("embedding todo after update = %d, %v", count, err)
	}
	embRows, err := EmbeddingRows(conn, "m1")
	if err != nil || len(embRows) != 2 || embRows[0].TrackID != "t1" || embRows[1].TrackID != "t2" {
		t.Fatalf("embedding rows = %+v, %v", embRows, err)
	}
	if embRows[0].RowID == 0 {
		t.Fatal("rowid not selected")
	}
	embIDs, err := EmbeddingIDs(conn, "m1")
	if err != nil || len(embIDs) != 2 {
		t.Fatalf("embedding ids = %v, %v", embIDs, err)
	}

	if err := InsertTag(conn, TagRow{TrackID: "t4", Version: "v1", Values: [6]float32{1}, TaggedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := InsertLoudness(conn, LoudnessRow{TrackID: "t1", Version: "v1", Momentary: []byte{1, 2}}); err != nil {
		t.Fatal(err)
	}
	if err := InsertLoudness(conn, LoudnessRow{TrackID: "t10", Version: "v1", Momentary: []byte{3, 4}}); err != nil {
		t.Fatal(err)
	}
	stored, err := StoredIDs(conn)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"t1", "t2", "t3", "t4", "t9", "t10"} {
		if _, ok := stored[id]; !ok {
			t.Errorf("stored ids missing %s", id)
		}
	}
	// DeleteTracks removes every row for the ids across all analysis tables.
	if _, err := conn.Exec("INSERT INTO track_tags (track_id, version, tagged_at) VALUES ('t1', 'v1', 1)"); err != nil {
		t.Fatal(err)
	}
	if n, err := DeleteTracks(conn, []string{"t1", "t3", "t9", "t4", "t10"}); err != nil || n != 5 {
		t.Fatalf("DeleteTracks = %d, %v", n, err)
	}
	if got, _ := LoudnessRowByTrack(conn, "t1"); got != nil {
		t.Fatal("t1 loudness should be deleted")
	}
	if got, _ := LoudnessRowByTrack(conn, "t10"); got != nil {
		t.Fatal("t10 loudness should be deleted")
	}
	if got, _ := FeatureRow(conn, "t1"); got != nil {
		t.Fatal("t1 feature should be deleted")
	}
	if emb, _ := EmbeddingRows(conn, "m1"); len(emb) != 1 || emb[0].TrackID != "t2" {
		t.Fatalf("embeddings after delete = %+v", emb)
	}
	stored, _ = StoredIDs(conn)
	if len(stored) != 1 || func() bool { _, ok := stored["t2"]; return ok }() == false {
		t.Fatalf("stored ids after delete = %v", stored)
	}
	if n, err := DeleteTracks(conn, nil); err != nil || n != 0 {
		t.Fatalf("empty DeleteTracks = %d, %v", n, err)
	}
}

func TestDimsConcurrent(t *testing.T) {
	conn := openAnalysis(t)
	if err := SetDims(conn, "low", []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 8)
	for i := 0; i < 4; i++ {
		go func() {
			for j := 0; j < 20; j++ {
				if names, err := Dims(conn, "low"); err != nil || len(names) != 2 {
					done <- err
					return
				}
			}
			done <- nil
		}()
		go func() {
			for j := 0; j < 4; j++ {
				if err := SetDims(conn, "low", []string{"a", "b"}); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
	}
	for i := 0; i < 8; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestTags(t *testing.T) {
	conn := openAnalysis(t)
	want := []string{
		"valence", "energy", "danceability", "instrumentalness",
		"acousticness", "loudness",
	}
	if len(Targets) != 6 || TargetCount != 6 {
		t.Fatalf("targets length = %d", len(Targets))
	}
	for i, name := range want {
		if Targets[i] != name {
			t.Errorf("target %d = %q, want %q", i, Targets[i], name)
		}
	}
	if TagColumns != "valence, energy, danceability, instrumentalness, acousticness, loudness" {
		t.Fatalf("TagColumns = %q", TagColumns)
	}

	vals1 := [6]float32{0.1, 0.2, 0.3, 0.4, 0.5, 0.6}
	vals2 := [6]float32{1, 2, 3, 4, 5, 6}
	if err := InsertTag(conn, TagRow{TrackID: "t1", Version: "v1", Values: vals1, TaggedAt: 100}); err != nil {
		t.Fatal(err)
	}
	if err := InsertTags(conn, []TagRow{
		{TrackID: "t2", Version: "v1", Values: vals2, TaggedAt: 101},
		{TrackID: "t3", Version: "v2", Values: vals1, TaggedAt: 102},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := TagForTrack(conn, "t1", "v1")
	if err != nil || got == nil {
		t.Fatalf("TagForTrack = %v, %v", got, err)
	}
	for i := range vals1 {
		if got[i] != vals1[i] {
			t.Errorf("tag[%d] = %v, want %v", i, got[i], vals1[i])
		}
	}
	if got, err := TagForTrack(conn, "t1", "other"); err != nil || got != nil {
		t.Fatalf("missing tag = %v, %v", got, err)
	}
	all, err := TagsByTrack(conn, "v1")
	if err != nil || len(all) != 2 || all["t2"][5] != 6 {
		t.Fatalf("TagsByTrack = %v, %v", all, err)
	}
	if _, err := conn.Exec(
		"INSERT INTO track_tags (track_id, version, valence, energy, tagged_at) VALUES ('t5', 'v1', NULL, 1.5, 0)"); err != nil {
		t.Fatal(err)
	}
	nullable, err := TagForTrack(conn, "t5", "v1")
	if err != nil || nullable == nil || !math.IsNaN(float64(nullable[0])) || nullable[1] != 1.5 {
		t.Fatalf("nullable tag = %v, %v", nullable, err)
	}

	for _, id := range []string{"t1", "t2", "t3", "t4"} {
		if err := InsertFeature(conn, Feature{
			TrackID: id, Version: "v1", Lowlevel: []byte{byte(len(id))},
			Vectors: []byte{1, 2},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if count, err := PendingTagCount(conn, "v1"); err != nil || count != 2 {
		t.Fatalf("PendingTagCount = %d, %v", count, err)
	}
	pending, err := PendingTagRows(conn, "v1")
	if err != nil || len(pending) != 2 {
		t.Fatalf("PendingTagRows = %+v, %v", pending, err)
	}
	foundT4 := false
	for _, row := range pending {
		if row.TrackID == "t4" {
			foundT4 = true
			if string(row.Lowlevel) != string([]byte{2}) || string(row.Vectors) != string([]byte{1, 2}) {
				t.Errorf("pending t4 blobs = %v %v", row.Lowlevel, row.Vectors)
			}
		}
	}
	if !foundT4 {
		t.Fatal("pending rows missing t4")
	}
}

func TestJobs(t *testing.T) {
	conn := openIndex(t)
	if pending, err := PendingJob(conn, "refresh"); err != nil || pending != nil {
		t.Fatalf("initial pending = %v, %v", pending, err)
	}
	id1, err := InsertJob(conn, "refresh", 100)
	if err != nil {
		t.Fatal(err)
	}
	id2, err := InsertJob(conn, "analysis", 101)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := PendingJob(conn, "refresh")
	if err != nil || pending == nil || *pending != id1 {
		t.Fatalf("pending = %v, %v", pending, err)
	}
	claimed, err := ClaimJob(conn, 200, "worker-a")
	if err != nil || claimed == nil || claimed.ID != id1 || claimed.Status != "running" ||
		claimed.StartedAt == nil || *claimed.StartedAt != 200 || claimed.FinishedAt != nil {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	claimed2, err := ClaimJob(conn, 201, "worker-b")
	if err != nil || claimed2 == nil || claimed2.ID != id2 {
		t.Fatalf("second claim = %+v, %v", claimed2, err)
	}
	if none, err := ClaimJob(conn, 202); err != nil || none != nil {
		t.Fatalf("empty claim = %+v, %v", none, err)
	}
	pending, _ = PendingJob(conn, "refresh")
	if pending == nil || *pending != id1 {
		t.Fatalf("running job should count pending: %v", pending)
	}
	if err := ProgressJob(conn, id1, "worker-a", 5, 10); err != nil {
		t.Fatal(err)
	}
	got, err := GetJob(conn, id1)
	if err != nil || got.Done != 5 || got.Total != 10 {
		t.Fatalf("progress = %+v, %v", got, err)
	}
	if err := FinishJob(conn, id1, "worker-a", 300, `{"tracks":2}`); err != nil {
		t.Fatal(err)
	}
	got, _ = GetJob(conn, id1)
	if got.Status != "done" || got.FinishedAt == nil || *got.FinishedAt != 300 ||
		got.Message != "" || got.Result != `{"tracks":2}` {
		t.Fatalf("finished job = %+v", got)
	}
	if err := FailJob(conn, id2, "worker-b", 301, "boom"); err != nil {
		t.Fatal(err)
	}
	got, _ = GetJob(conn, id2)
	if got.Status != "failed" || got.Message != "boom" || got.FinishedAt == nil || *got.FinishedAt != 301 {
		t.Fatalf("failed job = %+v", got)
	}
	last, err := LastJob(conn, "refresh")
	if err != nil || last == nil || last.ID != id1 {
		t.Fatalf("last = %+v, %v", last, err)
	}
	if last, err := LastJob(conn, "missing"); err != nil || last != nil {
		t.Fatalf("last missing = %+v, %v", last, err)
	}
	if got, err := GetJob(conn, 9999); err != nil || got != nil {
		t.Fatalf("missing job = %+v, %v", got, err)
	}
	recent, err := RecentJobs(conn, 10)
	if err != nil || len(recent) != 2 || recent[0].ID != id2 || recent[1].ID != id1 {
		t.Fatalf("recent = %+v, %v", recent, err)
	}
	recent, _ = RecentJobs(conn, 1)
	if len(recent) != 1 || recent[0].ID != id2 {
		t.Fatalf("recent limit = %+v", recent)
	}

	id3, err := InsertJob(conn, "years", 400)
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := ClaimJob(conn, 401, "worker-a"); err != nil || claimed == nil || claimed.ID != id3 {
		t.Fatalf("claim id3 = %+v, %v", claimed, err)
	}
	if err := TouchLease(conn, id3, "worker-a", 401); err != nil {
		t.Fatal(err)
	}
	if requeued, err := RequeueStaleJobs(conn, 450, 60); err != nil || requeued != 0 {
		t.Fatalf("fresh lease requeue = %d, %v", requeued, err)
	}
	if got, _ = GetJob(conn, id3); got.Status != "running" {
		t.Fatalf("fresh lease job = %+v", got)
	}
	if requeued, err := RequeueStaleJobs(conn, 500, 60); err != nil || requeued != 1 {
		t.Fatalf("stale lease requeue = %d, %v", requeued, err)
	}
	got, _ = GetJob(conn, id3)
	if got.Status != "queued" || got.StartedAt != nil {
		t.Fatalf("requeued job = %+v", got)
	}
	var leaseCount int
	if err := conn.QueryRow("SELECT COUNT(*) FROM job_leases WHERE job_id = ?", id3).Scan(&leaseCount); err != nil || leaseCount != 0 {
		t.Fatalf("requeued job kept lease: %d %v", leaseCount, err)
	}
	id4, err := InsertJob(conn, "refresh", 500)
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := ClaimJob(conn, 501, "worker-b"); err != nil || claimed == nil || claimed.ID != id3 {
		t.Fatalf("reclaim id3 = %+v, %v", claimed, err)
	}
	if claimed, err := ClaimJob(conn, 501, "worker-b"); err != nil || claimed == nil || claimed.ID != id4 {
		t.Fatalf("claim id4 = %+v, %v", claimed, err)
	}
	if err := RequeueJob(conn, id4, "worker-b"); err != nil {
		t.Fatal(err)
	}
	if err := RequeueJob(conn, id4, "worker-a"); !errors.Is(err, ErrLeaseNotHeld) {
		t.Fatalf("stale worker requeue = %v, want lease lost", err)
	}
	if err := ProgressJob(conn, id4, "worker-a", 1, 2); !errors.Is(err, ErrLeaseNotHeld) {
		t.Fatalf("stale worker progress = %v, want lease lost", err)
	}
	if err := FinishJob(conn, id4, "worker-a", 501, "{}"); !errors.Is(err, ErrLeaseNotHeld) {
		t.Fatalf("stale worker finish = %v, want lease lost", err)
	}
	if err := FailJob(conn, id4, "worker-a", 501, "no"); !errors.Is(err, ErrLeaseNotHeld) {
		t.Fatalf("stale worker fail = %v, want lease lost", err)
	}
	if got, _ := GetJob(conn, id4); got.Status != "queued" || got.StartedAt != nil {
		t.Fatalf("explicit requeue = %+v", got)
	}

	// Coverage counts join playable tracks with labels and popularity.
	if err := ReplaceTracks(conn, []model.Track{
		sampleTrack("t1"),
		{ID: "t2", URI: "", Title: "Unplayable", AlbumID: "alb2"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := InsertLabels(conn, []LabelPair{{"t1", "Rock"}}, "tag"); err != nil {
		t.Fatal(err)
	}
	if err := ReplacePopularity(conn, []PopularityEntry{
		{TrackID: "t1", Playcount: 3, Users: 1, Source: "listenbrainz", FetchedAt: 1},
		{TrackID: "t2", Playcount: 4, Users: 1, Source: "listenbrainz", FetchedAt: 1},
	}); err != nil {
		t.Fatal(err)
	}
	cov, err := CoverageCounts(conn)
	if err != nil || cov.Total != 1 || cov.GenreKnown != 1 || cov.PopularityKnown != 1 {
		t.Fatalf("coverage counts = %+v, %v", cov, err)
	}
}

func TestAssignTrackLabelWithVetoMatch(t *testing.T) {
	conn := openIndex(t)
	if err := ReplaceTracks(conn, []model.Track{sampleTrack("t1")}); err != nil {
		t.Fatal(err)
	}
	if err := VetoLabels(conn, []LabelPair{{TrackID: "t1", Label: "Post-Rock"}}); err != nil {
		t.Fatal(err)
	}
	match := func(label string) bool { return label == "Post-Rock" || label == "Post Rock" }
	if err := AssignTrackLabelWithVetoMatch(conn, []string{"t1"}, "Post Rock", "manual", match); err != nil {
		t.Fatal(err)
	}
	vetoes, err := queryVetoesForTest(conn)
	if err != nil {
		t.Fatal(err)
	}
	if len(vetoes) != 0 {
		t.Fatalf("matching veto survived assignment: %v", vetoes)
	}
}

func queryVetoesForTest(conn *sql.DB) ([]LabelPair, error) {
	return queryRows(conn, "SELECT track_id, label FROM track_genre_veto",
		func(rows *sql.Rows) (LabelPair, error) {
			var id, label sql.NullString
			if err := rows.Scan(&id, &label); err != nil {
				return LabelPair{}, err
			}
			return LabelPair{TrackID: textValue(id), Label: textValue(label)}, nil
		})
}

func TestEnrichment(t *testing.T) {
	conn := openIndex(t)
	if mbid, err := CachedMBID(conn, "Artist"); err != nil || mbid != nil {
		t.Fatalf("missing mbid = %v, %v", mbid, err)
	}
	if err := RememberMBID(conn, "Artist", "mbid-1", "subsonic", 100); err != nil {
		t.Fatal(err)
	}
	mbid, err := CachedMBID(conn, "Artist")
	if err != nil || mbid == nil || *mbid != "mbid-1" {
		t.Fatalf("cached mbid = %v, %v", mbid, err)
	}
	if err := RememberMBID(conn, "Artist", "mbid-2", "musicbrainz", 200); err != nil {
		t.Fatal(err)
	}
	mbid, _ = CachedMBID(conn, "Artist")
	if *mbid != "mbid-2" {
		t.Fatalf("upsert mbid = %q", *mbid)
	}

	if err := RememberMBGenres(conn, "artist", "mbid-1", `[{"name":"rock","votes":3}]`, 1000); err != nil {
		t.Fatal(err)
	}
	rows, err := MBGenreRows(conn)
	if err != nil || len(rows) != 1 || rows[0].ArtistKey != "artist" ||
		rows[0].Genres != `[{"name":"rock","votes":3}]` {
		t.Fatalf("mb genre rows = %+v, %v", rows, err)
	}
	freshKeys, err := FreshMBGenreKeys(conn, 1000)
	if err != nil || len(freshKeys) != 1 {
		t.Fatalf("fresh mb keys = %v, %v", freshKeys, err)
	}
	freshKeys, _ = FreshMBGenreKeys(conn, 1001)
	if len(freshKeys) != 0 {
		t.Fatalf("stale mb keys = %v", freshKeys)
	}

	if cached, err := CachedReleaseGenres(conn, "rel1"); err != nil || cached != nil {
		t.Fatalf("missing release genres = %v, %v", cached, err)
	}
	if err := RememberReleaseGenres(conn, "rel1", `[]`, 1000); err != nil {
		t.Fatal(err)
	}
	empty, err := CachedReleaseGenres(conn, "rel1")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty release genres = %v, %v", empty, err)
	}
	if err := RememberReleaseGenres(conn, "rel2", `[{"name":"jazz","votes":2}]`, 1000); err != nil {
		t.Fatal(err)
	}
	rel2, err := CachedReleaseGenres(conn, "rel2")
	if err != nil || len(rel2) != 1 || rel2[0]["name"] != "jazz" {
		t.Fatalf("release genres = %v, %v", rel2, err)
	}
	byID, err := ReleaseGenresByID(conn)
	if err != nil || len(byID) != 2 || len(byID["rel1"]) != 0 || len(byID["rel2"]) != 1 {
		t.Fatalf("release genres by id = %v, %v", byID, err)
	}
	if _, err := conn.Exec(
		"INSERT INTO mb_release_genres (release_id, genres, fetched_at) VALUES ('rel3', 'notjson', 1), ('rel4', 'null', 1)"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"rel3", "rel4"} {
		if _, err := CachedReleaseGenres(conn, id); err == nil {
			t.Fatalf("invalid cached JSON %s should error", id)
		}
	}
	if _, err := ReleaseGenresByID(conn); err == nil {
		t.Fatal("corrupt cached release row should fail the batch read")
	}
	freshReleases, err := FreshReleaseGenreIDs(conn, 1000)
	if err != nil || len(freshReleases) != 2 {
		t.Fatalf("fresh releases = %v, %v", freshReleases, err)
	}
	if _, ok := freshReleases["rel3"]; ok {
		t.Fatal("rel3 should not be fresh")
	}

	if err := RememberYear(conn, "release:rel1", "rel1", 1999, 5000); err != nil {
		t.Fatal(err)
	}
	freshYear, err := FreshYearKeys(conn, 5000)
	if err != nil || len(freshYear) != 1 {
		t.Fatalf("fresh years = %v, %v", freshYear, err)
	}
	freshYear, _ = FreshYearKeys(conn, 5001)
	if len(freshYear) != 0 {
		t.Fatalf("stale years = %v", freshYear)
	}

	if err := ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "u1", Title: "One", MbzRecording: "rec1"},
		{ID: "t2", URI: "u2", Title: "Two", MbzRecording: "rec2"},
		{ID: "t3", URI: "u3", Title: "Three"},
		{ID: "t4", URI: "", Title: "Four", MbzRecording: "rec4"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ReplacePopularity(conn, []PopularityEntry{
		{TrackID: "t1", Playcount: 10, Users: 2, Source: "listenbrainz", FetchedAt: 50},
		{TrackID: "t3", Playcount: 5, Users: 1, Source: "lastfm", FetchedAt: 50},
	}); err != nil {
		t.Fatal(err)
	}
	pop, err := Popularity(conn)
	if err != nil || len(pop) != 2 {
		t.Fatalf("popularity = %+v, %v", pop, err)
	}
	missing, err := MissingPopularity(conn, ArtistDenominatorTotal)
	if err != nil || missing != 1 {
		t.Fatalf("missing popularity = %d, %v", missing, err)
	}

	// Artist denominators are stored by record-artist name; a checked miss still
	// clears the artist from the missing list. Tracks credit different artists
	// under the same album artist and must group into one denominator row.
	if err := ReplaceTracks(conn, []model.Track{
		{ID: "a1", URI: "u1", Title: "One", Artist: "Credit One", AlbumArtist: "Band", AlbumArtistID: "art-1"},
		{ID: "a2", URI: "u2", Title: "Two", Artist: "Credit Two", AlbumArtist: "Band", AlbumArtistID: "art-1"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ReplacePopularity(conn, []PopularityEntry{
		{TrackID: "a1", Playcount: 100, Users: 2, Source: "listenbrainz", FetchedAt: 50},
	}); err != nil {
		t.Fatal(err)
	}
	need, err := ArtistsMissingPopularity(conn, ArtistDenominatorTotal)
	if err != nil || len(need) != 1 || need[0].Artist != "Band" || need[0].ArtistID != "art-1" {
		t.Fatalf("missing artist popularity = %+v, %v", need, err)
	}
	if missing, err := MissingPopularity(conn, ArtistDenominatorTotal); err != nil || missing != 1 {
		t.Fatalf("missing popularity with artist = %d, %v", missing, err)
	}
	// A checked miss clears the artist until a real MBID arrives; learning the
	// MBID invalidates the miss so the next popularity pass asks again.
	if err := ReplaceArtistPopularity(conn, []ArtistPopularityEntry{{
		Artist: "Band", MBID: "", Denominator: ArtistDenominatorTotal,
		Playcount: 0, Source: "listenbrainz", FetchedAt: 51,
	}}); err != nil {
		t.Fatal(err)
	}
	if missing, err := MissingPopularity(conn, ArtistDenominatorTotal); err != nil || missing != 0 {
		t.Fatalf("missing popularity after checked miss = %d, %v", missing, err)
	}
	if err := RememberMBID(conn, "Band", "band-mbid", "subsonic", 52); err != nil {
		t.Fatal(err)
	}
	need, err = ArtistsMissingPopularity(conn, ArtistDenominatorTotal)
	if err != nil || len(need) != 1 || need[0].MBID != "band-mbid" {
		t.Fatalf("missing after new mbid = %+v, %v", need, err)
	}
	if missing, err := MissingPopularity(conn, ArtistDenominatorTotal); err != nil || missing != 1 {
		t.Fatalf("missing popularity after new mbid = %d, %v", missing, err)
	}
	if err := ReplaceArtistPopularity(conn, []ArtistPopularityEntry{{
		Artist: "Band", MBID: "band-mbid", Denominator: ArtistDenominatorTotal,
		Playcount: 1000, Source: "listenbrainz", FetchedAt: 53,
	}}); err != nil {
		t.Fatal(err)
	}
	peaks, err := ArtistPopularity(conn, ArtistDenominatorTotal)
	if err != nil || peaks["Band"].Playcount != 1000 || peaks["Band"].Denominator != ArtistDenominatorTotal {
		t.Fatalf("artist popularity = %v, %v", peaks, err)
	}
	if need, err := ArtistsMissingPopularity(conn, ArtistDenominatorTotal); err != nil || len(need) != 0 {
		t.Fatalf("artist missing after total = %+v, %v", need, err)
	}
	// Strict modes: a peak request treats total rows as missing and never
	// returns them from ArtistPopularity.
	if need, err := ArtistsMissingPopularity(conn, ArtistDenominatorPeak); err != nil || len(need) != 1 || need[0].Artist != "Band" {
		t.Fatalf("missing peak after total = %+v, %v", need, err)
	}
	if missing, err := MissingPopularity(conn, ArtistDenominatorPeak); err != nil || missing != 1 {
		t.Fatalf("missing peak count after total = %d, %v", missing, err)
	}
	if peaks, err := ArtistPopularity(conn, ArtistDenominatorPeak); err != nil || len(peaks) != 0 {
		t.Fatalf("peak mode returned total row: %v, %v", peaks, err)
	}
	if err := ResetArtistPopularity(conn, ArtistDenominatorPeak); err != nil {
		t.Fatal(err)
	}
	if peaks, err := ArtistPopularity(conn, ArtistDenominatorTotal); err != nil || len(peaks) != 0 {
		t.Fatalf("artist popularity after reset = %v, %v", peaks, err)
	}
	if requested, err := Meta(conn, PopularityRefreshMeta, ""); err != nil || requested != "1" {
		t.Fatalf("refresh request = %q, %v", requested, err)
	}
	if err := ReplaceArtistPopularity(conn, []ArtistPopularityEntry{{
		Artist: "Band", MBID: "band-mbid", Denominator: ArtistDenominatorPeak,
		Playcount: 500, Source: "listenbrainz", FetchedAt: 54,
	}}); err != nil {
		t.Fatal(err)
	}
	if need, err := ArtistsMissingPopularity(conn, ArtistDenominatorPeak); err != nil || len(need) != 0 {
		t.Fatalf("artist still missing after peak = %+v, %v", need, err)
	}
	if need, err := ArtistsMissingPopularity(conn, ArtistDenominatorTotal); err != nil || len(need) != 1 {
		t.Fatalf("total mode must treat peak rows as missing = %+v, %v", need, err)
	}
	if missing, err := MissingPopularity(conn, ArtistDenominatorPeak); err != nil || missing != 0 {
		t.Fatalf("missing popularity after peak = %d, %v", missing, err)
	}
	if missing, err := MissingPopularity(conn, ArtistDenominatorTotal); err != nil || missing != 1 {
		t.Fatalf("missing total count after peak = %d, %v", missing, err)
	}
}

func TestLabels(t *testing.T) {
	conn := openIndex(t)
	if err := ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "u1", Title: "One", Artist: "Artist A", Album: "Album 1", AlbumID: "alb1", TrackNo: 1, Year: 2000},
		{ID: "t2", URI: "u2", Title: "Two", Artist: "Artist A", Album: "Album 1", AlbumID: "alb1", TrackNo: 2, Year: 2000},
		{ID: "t3", URI: "", Title: "Three", Artist: "Artist B", Album: "Album 2", AlbumID: "alb2", TrackNo: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := InsertLabels(conn, []LabelPair{
		{"t1", "Rock"}, {"t1", "Electronic"}, {"t1", "Jazz"},
	}, "tag"); err != nil {
		t.Fatal(err)
	}
	if err := InsertLabels(conn, []LabelPair{{"t1", "Ambient"}}, "external"); err != nil {
		t.Fatal(err)
	}
	if err := InsertLabels(conn, []LabelPair{{"t2", "Rock"}}, "album"); err != nil {
		t.Fatal(err)
	}
	byTrack, err := LabelsByTrack(conn)
	if err != nil || len(byTrack["t1"]) != 4 || len(byTrack["t2"]) != 1 {
		t.Fatalf("labels by track = %v, %v", byTrack, err)
	}
	counts, err := LabelCounts(conn)
	if err != nil || len(counts) != 4 {
		t.Fatalf("label counts = %+v, %v", counts, err)
	}
	sorted, err := LabelCountsByTracks(conn)
	if err != nil || len(sorted) != 4 || sorted[0].Label != "Rock" || sorted[0].Count != 2 ||
		sorted[1].Label != "Ambient" || sorted[2].Label != "Electronic" ||
		sorted[3].Label != "Jazz" {
		t.Fatalf("label counts sorted = %+v, %v", sorted, err)
	}
	distinct, err := DistinctLabels(conn)
	if err != nil || len(distinct) != 4 || distinct[0] != "Ambient" || distinct[3] != "Rock" {
		t.Fatalf("distinct = %v, %v", distinct, err)
	}
	known, err := KnownLabels(conn)
	if err != nil || len(known) != 4 {
		t.Fatalf("known = %v, %v", known, err)
	}
	allRows, err := AllLabelRows(conn)
	if err != nil || len(allRows) != 5 {
		t.Fatalf("all label rows = %+v, %v", allRows, err)
	}

	if err := ReplaceRawGenres(conn, []RawGenre{
		{"t1", "post-rock"}, {"t1", "Post Rock"}, {"t2", "post-rock"},
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := RawGenreCounts(conn)
	if err != nil || len(raw) != 2 || raw[0].Genre != "post-rock" || raw[0].Count != 2 {
		t.Fatalf("raw genre counts = %+v, %v", raw, err)
	}
	sources, err := LabelSourceCounts(conn)
	if err != nil || len(sources) != 3 {
		t.Fatalf("source counts = %+v, %v", sources, err)
	}
	albumSources, err := AlbumGenreSources(conn)
	if err != nil || len(albumSources) != 5 || albumSources[0].AlbumID != "alb1" {
		t.Fatalf("album genre sources = %+v, %v", albumSources, err)
	}

	if err := VetoLabels(conn, []LabelPair{{"t1", "Rock"}}); err != nil {
		t.Fatal(err)
	}
	vetoes, err := Vetoes(conn)
	if err != nil || len(vetoes) != 1 || vetoes[0].Label != "Rock" {
		t.Fatalf("vetoes = %+v, %v", vetoes, err)
	}

	if total, err := ExplorerTotal(conn, []string{"Rock"}); err != nil || total != 2 {
		t.Fatalf("explorer total = %d, %v", total, err)
	}
	if total, err := ExplorerTotal(conn, nil); err != nil || total != 0 {
		t.Fatalf("empty explorer total = %d, %v", total, err)
	}
	if albums, err := ExplorerAlbums(conn, []string{"Rock"}); err != nil || albums != 1 {
		t.Fatalf("explorer albums = %d, %v", albums, err)
	}
	explorer, err := ExplorerRows(conn, []string{"Rock"}, 10)
	if err != nil || len(explorer) != 2 || explorer[0].ID != "t1" || explorer[1].ID != "t2" ||
		explorer[0].Artist != "Artist A" || explorer[0].Year != 2000 {
		t.Fatalf("explorer rows = %+v, %v", explorer, err)
	}
	explorer, err = ExplorerRows(conn, []string{"Rock"}, 1)
	if err != nil || len(explorer) != 1 {
		t.Fatalf("explorer limit = %+v, %v", explorer, err)
	}
	genreRows, err := GenresForTracks(conn, []string{"t1", "t2"})
	if err != nil || len(genreRows) != 5 {
		t.Fatalf("genres for tracks = %+v, %v", genreRows, err)
	}

	if count, err := CountWithSource(conn, "tag", []string{"t1", "t2"}); err != nil || count != 1 {
		t.Fatalf("count with source = %d, %v", count, err)
	}
	if err := DeleteNonTagLabels(conn, []string{"t1"}); err != nil {
		t.Fatal(err)
	}
	// t1 keeps Rock, Electronic and Jazz (tag) and loses Ambient (external).
	byTrack, _ = LabelsByTrack(conn)
	if len(byTrack["t1"]) != 3 {
		t.Fatalf("t1 after delete non-tag = %v", byTrack["t1"])
	}

	// t2 has album Rock; add an external and a tag label, then drop non-tags.
	if err := InsertLabels(conn, []LabelPair{{"t2", "Blues"}}, "external"); err != nil {
		t.Fatal(err)
	}
	if err := InsertLabels(conn, []LabelPair{{"t2", "Soul"}}, "tag"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteNonTagLabels(conn, []string{"t2"}); err != nil {
		t.Fatal(err)
	}
	byTrack, _ = LabelsByTrack(conn)
	if len(byTrack["t2"]) != 1 || byTrack["t2"][0] != "Soul" {
		t.Fatalf("t2 after delete non-tag = %v", byTrack["t2"])
	}
	if err := DeleteLabelsForTracks(conn, []string{"t2"}, "soul"); err != nil {
		t.Fatal(err)
	}
	byTrack, _ = LabelsByTrack(conn)
	if len(byTrack["t2"]) != 0 {
		t.Fatalf("t2 after case-insensitive delete = %v", byTrack["t2"])
	}

	if err := InsertLabels(conn, []LabelPair{{"t2", "Rock"}, {"t2", "Blues"}}, "manual"); err != nil {
		t.Fatal(err)
	}
	if err := InsertLabels(conn, []LabelPair{{"t2", "Rock"}}, "manual"); err != nil {
		t.Fatal(err)
	}
	deleted, err := DeleteLabels(conn, []LabelPair{{"t2", "Blues"}})
	if err != nil || deleted != 1 {
		t.Fatalf("DeleteLabels = %d, %v", deleted, err)
	}
	deleted, err = DeleteLabels(conn, []LabelPair{{"t2", "Blues"}})
	if err != nil || deleted != 0 {
		t.Fatalf("second DeleteLabels = %d, %v", deleted, err)
	}
	if err := Relabel(conn, "Rock2", "Rock"); err != nil {
		t.Fatal(err)
	}
	byTrack, _ = LabelsByTrack(conn)
	if len(byTrack["t1"]) != 3 || len(byTrack["t2"]) != 1 || byTrack["t2"][0] != "Rock2" {
		t.Fatalf("after relabel: t1=%v t2=%v", byTrack["t1"], byTrack["t2"])
	}
}

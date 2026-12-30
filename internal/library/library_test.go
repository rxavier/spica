package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/genres"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/settings"
	"github.com/rxavier/spica/internal/store"
	"github.com/rxavier/spica/internal/subsonic"
)

func setSubsonic(t *testing.T, baseURL string) {
	t.Helper()
	if err := settings.SetSubsonic(settings.Subsonic{
		URL: baseURL, Auth: settings.AuthPassword, Username: "u", Password: "p",
	}); err != nil {
		t.Fatal(err)
	}
}

func setupSubsonicConfig(t *testing.T, baseURL string) {
	t.Helper()
	oldDir := config.StateDir
	t.Cleanup(func() {
		config.StateDir = oldDir
		subsonic.ResetSalt()
		genres.ResetCache()
		settings.ResetCache()
	})
	config.StateDir = t.TempDir()
	settings.ResetCache()
	if baseURL != "" {
		setSubsonic(t, baseURL)
	}
	subsonic.ResetSalt()
	genres.ResetCache()
}

func TestConnectCreatesAllSchemas(t *testing.T) {
	conn, err := Connect(filepath.Join(t.TempDir(), "nested", "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tables := []string{
		"tracks", "track_genres", "track_raw_genres", "track_popularity",
		"track_genre_veto", "mb_artist_genres", "album_art", "index_meta",
		"artist_mbids", "mb_release_genres", "year_lookups", "jobs",
	}
	for _, table := range tables {
		var name string
		err := conn.QueryRow(
			"SELECT name FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&name)
		if err != nil {
			t.Errorf("missing table %q: %v", table, err)
		}
	}
}

func insertTracks(t *testing.T, conn *sql.DB, tracks ...model.Track) {
	t.Helper()
	if err := store.ReplaceTracks(conn, tracks); err != nil {
		t.Fatal(err)
	}
}

func TestSelectMB(t *testing.T) {
	got := SelectMB([]GenreVote{
		{Name: "Art Rock", Votes: 2},
		{Name: "Prog", Votes: 2},
		{Name: "Rock", Votes: 1},
	})
	if strings.Join(got, "|") != "Art Rock|Prog" {
		t.Fatalf("SelectMB = %v", got)
	}
	if got := SelectMB(nil); len(got) != 0 {
		t.Fatalf("empty = %v", got)
	}
	got = SelectMB([]GenreVote{{Name: "Zeta", Votes: 5}, {Name: "Alpha", Votes: 5}})
	if strings.Join(got, "|") != "Alpha|Zeta" {
		t.Fatalf("tie order = %v", got)
	}
}

func TestCanonicalEntriesSkipsNonGenresAndMergesMaxVotes(t *testing.T) {
	got := canonicalEntries([]GenreVote{
		{Name: "instrumental", Votes: 99},
		{Name: "prog", Votes: 2},
		{Name: "progressive", Votes: 5},
	})
	if len(got) != 1 || got[0].Name != "Progressive Rock" || got[0].Votes != 5 {
		t.Fatalf("canonicalEntries = %#v", got)
	}
}

func TestInheritedLabelsRespectsCoverageAndShare(t *testing.T) {
	meta := []trackMeta{
		{ID: "a1", Album: "A", Artist: "X"},
		{ID: "a2", Album: "A", Artist: "X"},
		{ID: "a3", Album: "A", Artist: "X"},
		// Album B is only 1/5 tagged (20% < 25% coverage): nothing is inherited.
		{ID: "b1", Album: "B", Artist: "Y"},
		{ID: "b2", Album: "B", Artist: "Y"},
		{ID: "b3", Album: "B", Artist: "Y"},
		{ID: "b4", Album: "B", Artist: "Y"},
		{ID: "b5", Album: "B", Artist: "Y"},
	}
	native := map[string][]string{
		"a1": {"Rock"},
		"a2": {"Rock"},
		"b1": {"Indie"},
	}
	got := inheritedLabels(meta, native)
	if len(got) != 1 {
		t.Fatalf("inherited = %#v", got)
	}
	if got[0].TrackID != "a3" || got[0].Label != "Rock" || got[0].Source != "album" {
		t.Fatalf("inherited = %#v", got[0])
	}
}

func TestLibraryDigestIgnoresClockAndChangesWithContent(t *testing.T) {
	gain := -6.0
	peak := 0.9
	row := model.Track{
		ID: "id", URI: "uri", Title: "Title", Artist: "Artist",
		Album: "Album", AlbumID: "album_id", TrackNo: 1, Year: 1999,
		Genre: "Rock", Duration: 200, FetchedAt: 111,
		MbzAlbum: "mbz-album", MbzRecording: "mbz-track", ArtistID: "artist-id",
		AlbumArtist: "album artist", AlbumArtistID: "album-artist-id",
		AlbumArtistKey: "album artist", ReplayGainGain: &gain,
		ReplayGainPeak: &peak, Suffix: "flac",
	}
	labels := []store.GenreLabel{{TrackID: "id", Label: "Rock", Source: "tag"}}
	later := row
	later.FetchedAt = 222
	if LibraryDigest([]model.Track{row}, labels) != LibraryDigest([]model.Track{later}, labels) {
		t.Fatal("digest changed when only fetched_at moved")
	}
	changed := row
	changed.Title = "another title"
	if LibraryDigest([]model.Track{row}, labels) == LibraryDigest([]model.Track{changed}, labels) {
		t.Fatal("digest did not change with content")
	}
	if LibraryDigest([]model.Track{row}, labels) ==
		LibraryDigest([]model.Track{row}, []store.GenreLabel{{TrackID: "id", Label: "Indie", Source: "tag"}}) {
		t.Fatal("digest did not change with labels")
	}
}

func TestApplyGenrePrecedenceAndVetoes(t *testing.T) {
	conn, err := Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	insertTracks(t, conn,
		model.Track{ID: "t1", URI: "http://subsonic/1", Title: "One", Artist: "Band A", Album: "A", AlbumID: "al1"},
		model.Track{ID: "t2", URI: "http://subsonic/2", Title: "Two", Artist: "Band B", Album: "B", AlbumID: "al2"},
	)
	if err := store.RememberMBGenres(conn, "band a", "", `[{"name":"prog","votes":3},{"name":"art rock","votes":1}]`, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLabels(conn, []store.LabelPair{
		{TrackID: "t1", Label: "Indie"},
		{TrackID: "t2", Label: "Keep"},
	}, "tag"); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLabels(conn, []store.LabelPair{
		{TrackID: "t1", Label: "Old"},
	}, "external"); err != nil {
		t.Fatal(err)
	}
	var logs []string
	result, err := ApplyGenrePrecedence(conn, func(s string) { logs = append(logs, s) })
	if err != nil {
		t.Fatal(err)
	}
	if result["musicbrainz"] != 1 || result["with_file_tag"] != 1 {
		t.Fatalf("result = %v", result)
	}
	labels, err := LabelsByTrack(conn)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(labels["t1"], ","); !strings.Contains(got, "Indie") || !strings.Contains(got, "Progressive Rock") {
		t.Fatalf("t1 labels = %v", labels["t1"])
	}
	for _, label := range labels["t1"] {
		if label == "Old" {
			t.Fatalf("old external label survived: %v", labels["t1"])
		}
	}
	if got := strings.Join(labels["t2"], ","); got != "Keep" {
		t.Fatalf("t2 labels = %v", labels["t2"])
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "informed 1 track(s), 1 of them") {
		t.Fatalf("logs = %v", logs)
	}

	// A veto stored as an alias/collapsed name removes the matching stored label,
	// even without MusicBrainz rows.
	if err := store.VetoLabels(conn, []store.LabelPair{{TrackID: "t1", Label: "Prog"}}); err != nil {
		t.Fatal(err)
	}
	// "Prog" canonicalises to "Progressive Rock", which matches the stored MB row.
	removedResult, err := ApplyGenrePrecedence(conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	if removedResult["musicbrainz"] != 1 {
		t.Fatalf("removedResult = %v", removedResult)
	}
	labels, err = LabelsByTrack(conn)
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range labels["t1"] {
		if label == "Progressive Rock" {
			t.Fatalf("vetoed label survived: %v", labels["t1"])
		}
	}
}

func TestCorruptCachedGenresFailVisibly(t *testing.T) {
	conn, err := Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(
		"INSERT INTO mb_artist_genres (artist_key, mbid, genres, fetched_at) VALUES ('bad', '', 'notjson', 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := MBGenresByArtist(conn); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("MBGenresByArtist corrupt row error = %v", err)
	}
	if _, err := ApplyGenrePrecedence(conn, nil); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("ApplyGenrePrecedence corrupt row error = %v", err)
	}
	if _, err := conn.Exec(
		"UPDATE mb_artist_genres SET genres = 'null' WHERE artist_key = 'bad'"); err != nil {
		t.Fatal(err)
	}
	if _, err := MBGenresByArtist(conn); err == nil {
		t.Fatal("MBGenresByArtist accepted null payload")
	}
}

func TestGenreReportShapes(t *testing.T) {
	conn, err := Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	insertTracks(t, conn,
		model.Track{ID: "t1", URI: "u1", Title: "First", Artist: "Band A", Album: "Record", AlbumID: "al1", Year: 2001},
		model.Track{ID: "t2", URI: "u2", Title: "Second", Artist: "Band B", Album: "Other", AlbumID: "al2", Year: 2002},
		model.Track{ID: "t3", URI: "u3", Title: "Third", Artist: "Band C", Album: "None", AlbumID: "al3", Year: 2003},
	)
	if err := store.InsertLabels(conn, []store.LabelPair{
		{TrackID: "t1", Label: "Rock"},
		{TrackID: "t1", Label: "Indie"},
		{TrackID: "t2", Label: "Rock"},
	}, "tag"); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceRawGenres(conn, []store.RawGenre{
		{TrackID: "t1", Raw: "Post-Rock"},
		{TrackID: "t1", Raw: "Post Rock"},
		{TrackID: "t2", Raw: "Unknown Genre"},
	}); err != nil {
		t.Fatal(err)
	}

	report, err := GenreReport(conn)
	if err != nil {
		t.Fatal(err)
	}
	if report.UntaggedTracks != 1 {
		t.Fatalf("untagged = %d", report.UntaggedTracks)
	}
	if len(report.Labels) != 2 || report.Labels[0].Label != "Rock" || report.Labels[0].Tracks != 2 ||
		report.Labels[1].Label != "Indie" || report.Labels[1].Tracks != 1 {
		t.Fatalf("labels = %#v", report.Labels)
	}
	if len(report.Raw) != 3 {
		t.Fatalf("raw = %#v", report.Raw)
	}
	if len(report.Unmapped) != 1 || report.Unmapped[0].Raw != "Unknown Genre" ||
		report.Unmapped[0].Canonical != "Unknown Genre" || report.Unmapped[0].Tracks != 1 {
		t.Fatalf("unmapped = %#v", report.Unmapped)
	}
	src := report.Sources["tag"]
	if src.Tracks != 2 || src.Labels != 3 {
		t.Fatalf("sources = %#v", report.Sources)
	}
	// JSON key names must match the Python route.
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"labels", "raw", "unmapped", "sources", "untagged_tracks"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("missing JSON key %q in %s", key, encoded)
		}
	}
}

func TestLabelExplorerExpandsRollupsAndFormatsSources(t *testing.T) {
	conn, err := Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	insertTracks(t, conn,
		model.Track{ID: "t1", URI: "u1", Title: "First", Artist: "Band A",
			Album: "Record", AlbumID: "al1", Year: 2001, AlbumArtist: "Album Artist"},
		model.Track{ID: "t2", URI: "u2", Title: "Second", Artist: "Band B",
			Album: "Other", AlbumID: "al2", Year: 2002},
	)
	if err := store.InsertLabels(conn, []store.LabelPair{
		{TrackID: "t1", Label: "Punk Rock"},
		{TrackID: "t2", Label: "Punk Rock"},
	}, "tag"); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLabels(conn, []store.LabelPair{
		{TrackID: "t1", Label: "Indie"},
	}, "manual"); err != nil {
		t.Fatal(err)
	}

	explorer, err := LabelExplorer(conn, []string{"punk rock"})
	if err != nil {
		t.Fatal(err)
	}
	if explorer.Total != 2 || explorer.Albums != 2 || len(explorer.Tracks) != 2 {
		t.Fatalf("explorer = %#v", explorer)
	}
	first := explorer.Tracks[0]
	if first.ID != "t1" || first.Artist != "Album Artist" {
		t.Fatalf("first row = %#v", first)
	}
	if got := strings.Join(first.Genres, "|"); got != "Indie (by hand)|Punk Rock (file)" {
		t.Fatalf("genres = %q", got)
	}
	if got := strings.Join(explorer.Tracks[1].Genres, "|"); got != "Punk Rock (file)" {
		t.Fatalf("second genres = %q", got)
	}

	empty, err := LabelExplorer(conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Total != 0 || empty.Albums != 0 || empty.Tracks == nil || len(empty.Tracks) != 0 {
		t.Fatalf("empty explorer = %#v", empty)
	}
	encoded, err := json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"tracks":[]`) {
		t.Fatalf("empty tracks encoded as %s", encoded)
	}
}

func TestRebuildIndexEndToEnd(t *testing.T) {
	setupSubsonicConfig(t, "")
	var scanCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(v any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}
		switch r.URL.Path {
		case "/rest/getScanStatus":
			scanCalls.Add(1)
			write(map[string]any{"subsonic-response": map[string]any{
				"status":     "ok",
				"scanStatus": map[string]any{"scanning": "false", "lastScan": "mark-1"},
			}})
		case "/rest/getAlbumList2":
			write(map[string]any{"subsonic-response": map[string]any{
				"status": "ok",
				"albumList2": map[string]any{"album": []any{
					map[string]any{
						"id": "al1", "name": "Record", "artist": "Band A",
						"coverArt": "al-al1_hash", "year": "2001",
						"musicBrainzId": "mbz-album-1",
						"albumArtists":  []any{map[string]any{"id": "ar1", "name": "Band A"}},
					},
					map[string]any{
						"id": "al2", "name": "Other", "artist": "Band B",
						"year": 1999, "displayAlbumArtist": "Band B",
					},
				}},
			}})
		case "/rest/getAlbum":
			switch r.URL.Query().Get("id") {
			case "al1":
				write(map[string]any{"subsonic-response": map[string]any{
					"status": "ok",
					"album": map[string]any{"song": []any{
						map[string]any{
							"id": "s1", "title": "Track One", "artist": "Band A",
							"album": "Record", "albumId": "al1", "track": "1",
							"year": "2001", "duration": "200",
							"genres":     []any{map[string]any{"name": "Post-Rock"}, map[string]any{"name": "Post Rock"}},
							"replayGain": map[string]any{"trackGain": -6.0, "trackPeak": 0.9},
							"suffix":     "flac", "musicBrainzId": "mbz-rec-1", "artistId": "ar1",
						},
						map[string]any{
							"id": "s2", "title": "Track Two", "artist": "Band A",
							"album": "Record", "albumId": "al1", "track": 2,
							"year": 2001, "duration": 180, "genre": "Post-Rock",
							"suffix": "flac",
						},
						map[string]any{
							"id": "s3", "title": "Track Three", "artist": "Band A",
							"album": "Record", "albumId": "al1", "track": 3,
							"year": 2001, "duration": 170, "suffix": "flac",
						},
					}},
				}})
			case "al2":
				write(map[string]any{"subsonic-response": map[string]any{
					"status": "ok",
					"album": map[string]any{"song": []any{
						map[string]any{
							"id": "s4", "title": "Song Four", "artist": "Band B",
							"album": "Other", "albumId": "al2", "track": 1,
							"year": 1999, "duration": 240, "genre": "Indie",
							"suffix": "mp3",
						},
					}},
				}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL)

	conn, err := Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	var logs []string
	result, err := RebuildIndex(context.Background(), conn, func(s string) { logs = append(logs, s) }, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.Tracks != 4 || result.Albums != 2 || result.Failed != 0 || !result.Changed {
		t.Fatalf("result = %#v", result)
	}
	if scanCalls.Load() != 1 {
		t.Fatalf("scan calls = %d", scanCalls.Load())
	}
	if !strings.Contains(strings.Join(logs, "\n"), "indexed 4 tracks from 2 albums") {
		t.Fatalf("logs = %v", logs)
	}

	tracks, err := store.PlayableTracks(conn)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]model.Track{}
	for _, track := range tracks {
		byID[track.ID] = track
	}
	s1 := byID["s1"]
	if s1.TrackNo != 1 || s1.Duration != 200 || s1.Year != 2001 {
		t.Fatalf("loose ints not parsed: %#v", s1)
	}
	if s1.AlbumArtist != "Band A" || s1.AlbumArtistID != "ar1" || s1.AlbumArtistKey != "band a" {
		t.Fatalf("album artist = %#v", s1)
	}
	if s1.ReplayGainGain == nil || *s1.ReplayGainGain != -6.0 ||
		s1.ReplayGainPeak == nil || *s1.ReplayGainPeak != 0.9 {
		t.Fatalf("replaygain = %v %v", s1.ReplayGainGain, s1.ReplayGainPeak)
	}
	if !strings.Contains(s1.URI, "/rest/stream?") || subsonic.SongID(s1.URI) != "s1" {
		t.Fatalf("uri = %q", s1.URI)
	}
	if byID["s2"].ReplayGainGain != nil {
		t.Fatal("missing replaygain should be nil")
	}
	if byID["s3"].AlbumID != "al1" || byID["s4"].AlbumArtist != "Band B" {
		t.Fatalf("tracks = %#v", byID)
	}

	labels, err := LabelsByTrack(conn)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(labels["s1"], ",") != "Post Rock" {
		t.Fatalf("s1 labels = %v", labels["s1"])
	}
	if strings.Join(labels["s3"], ",") != "Post Rock" {
		t.Fatalf("inherited s3 labels = %v", labels["s3"])
	}
	if strings.Join(labels["s4"], ",") != "Indie" {
		t.Fatalf("s4 labels = %v", labels["s4"])
	}
	var source string
	if err := conn.QueryRow(
		"SELECT source FROM track_genres WHERE track_id='s3' AND label='Post Rock'").Scan(&source); err != nil {
		t.Fatal(err)
	}
	if source != "album" {
		t.Fatalf("s3 source = %q", source)
	}

	var coverID string
	if err := conn.QueryRow("SELECT cover_id FROM album_art WHERE album_id='al1'").Scan(&coverID); err != nil {
		t.Fatal(err)
	}
	if coverID != "al-al1_hash" {
		t.Fatalf("cover id = %q", coverID)
	}
	var albumCount int
	if err := conn.QueryRow("SELECT COUNT(*) FROM album_art").Scan(&albumCount); err != nil {
		t.Fatal(err)
	}
	if albumCount != 1 {
		t.Fatalf("album_art count = %d", albumCount)
	}

	digest, err := store.Meta(conn, "digest", "")
	if err != nil || digest == "" {
		t.Fatalf("digest = %q err=%v", digest, err)
	}
	if got, _ := store.Meta(conn, "last_scan", ""); got != "mark-1" {
		t.Fatalf("last_scan = %q", got)
	}
	if got, _ := store.Meta(conn, "scan_failed", ""); got != "" {
		t.Fatalf("scan_failed = %q", got)
	}
	if got, _ := store.Meta(conn, "scan_retry_after", ""); got != "" {
		t.Fatalf("scan_retry_after = %q", got)
	}

	// A second identical pass does not move the digest (the fetched_at clock is
	// skipped).
	again, err := RebuildIndex(context.Background(), conn, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if again.Changed || again.Tracks != 4 {
		t.Fatalf("second rebuild = %#v", again)
	}
}

func TestRollbackIndexMetaRestoresDurabilityMarkers(t *testing.T) {
	conn, err := Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for key, value := range map[string]string{
		"digest": "old-digest", "last_scan": "old-scan",
		"scan_failed": "1", "scan_retry_after": "42",
	} {
		if err := store.SetMeta(conn, key, value); err != nil {
			t.Fatal(err)
		}
	}
	result := IndexResult{
		Changed: true,
		previousMeta: map[string]string{
			"digest": "old-digest", "last_scan": "old-scan",
			"scan_failed": "1", "scan_retry_after": "42",
		},
	}
	for key, value := range map[string]string{
		"digest": "new-digest", "last_scan": "new-scan",
		"scan_failed": "", "scan_retry_after": "",
	} {
		if err := store.SetMeta(conn, key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := RollbackIndexMeta(conn, result); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"digest": "old-digest", "last_scan": "old-scan",
		"scan_failed": "1", "scan_retry_after": "42",
	} {
		if got, err := store.Meta(conn, key, ""); err != nil || got != want {
			t.Fatalf("%s = %q, %v; want %q", key, got, err, want)
		}
	}
}

func TestRebuildIndexPartialFailureKeepsOrphansThenCleanPassPrunes(t *testing.T) {
	setupSubsonicConfig(t, "")
	var broken atomic.Bool
	broken.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		write := func(v any) {
			_ = json.NewEncoder(w).Encode(v)
		}
		switch r.URL.Path {
		case "/rest/getScanStatus":
			write(map[string]any{"subsonic-response": map[string]any{
				"status": "ok", "scanStatus": map[string]any{"lastScan": "mark-1"},
			}})
		case "/rest/getAlbumList2":
			if broken.Load() {
				write(map[string]any{"subsonic-response": map[string]any{
					"status": "ok",
					"albumList2": map[string]any{"album": []any{
						map[string]any{"id": "bad", "name": "Bad album"},
					}},
				}})
			} else {
				write(map[string]any{"subsonic-response": map[string]any{
					"status": "ok", "albumList2": map[string]any{"album": []any{}},
				}})
			}
		case "/rest/getAlbum":
			write(map[string]any{"subsonic-response": map[string]any{
				"status": "failed", "error": map[string]any{"code": 70, "message": "gone"},
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	setSubsonic(t, srv.URL)

	conn, err := Connect(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "old", URI: "http://subsonic/old.flac", Title: "Old", Artist: "Band"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLabels(conn, []store.LabelPair{{TrackID: "old", Label: "Rock"}}, "musicbrainz"); err != nil {
		t.Fatal(err)
	}
	if err := store.ReplacePopularity(conn, []store.PopularityEntry{{
		TrackID: "old", Playcount: 10, Users: 1, Source: "listenbrainz", FetchedAt: 1,
	}}); err != nil {
		t.Fatal(err)
	}

	partial, err := RebuildIndex(context.Background(), conn, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if partial.Failed != 1 || partial.Albums != 1 || partial.Tracks != 0 {
		t.Fatalf("partial = %#v", partial)
	}
	var labelCount, popCount int
	_ = conn.QueryRow("SELECT COUNT(*) FROM track_genres").Scan(&labelCount)
	_ = conn.QueryRow("SELECT COUNT(*) FROM track_popularity").Scan(&popCount)
	if labelCount != 1 || popCount != 1 {
		t.Fatalf("orphans were pruned on a partial pass: labels=%d pop=%d", labelCount, popCount)
	}
	if got, _ := store.Meta(conn, "scan_failed", ""); got != "1" {
		t.Fatalf("scan_failed = %q", got)
	}
	if got, _ := store.Meta(conn, "scan_retry_after", ""); got == "" {
		t.Fatal("scan_retry_after should be set on failure")
	}
	if got, _ := store.Meta(conn, "last_scan", ""); got != "mark-1" {
		t.Fatalf("last_scan = %q", got)
	}

	broken.Store(false)
	clean, err := RebuildIndex(context.Background(), conn, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if clean.Failed != 0 {
		t.Fatalf("clean = %#v", clean)
	}
	_ = conn.QueryRow("SELECT COUNT(*) FROM track_genres").Scan(&labelCount)
	_ = conn.QueryRow("SELECT COUNT(*) FROM track_popularity").Scan(&popCount)
	if labelCount != 0 || popCount != 0 {
		t.Fatalf("clean pass did not prune orphans: labels=%d pop=%d", labelCount, popCount)
	}
	if got, _ := store.Meta(conn, "scan_retry_after", ""); got != "" {
		t.Fatalf("scan_retry_after = %q", got)
	}
}

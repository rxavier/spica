package years

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/store"
)

func newYearsDB(t *testing.T, tracks []model.Track) (*sql.DB, string) {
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
	return conn, path
}

func fixtureTracks() []model.Track {
	mk := func(id, title, artist, albumArtist, album string, fetched int64) model.Track {
		return model.Track{
			ID: id, URI: "http://navidrome/" + id + ".flac", Title: title,
			Artist: artist, AlbumArtist: albumArtist, Album: album,
			FetchedAt: fetched,
		}
	}
	tracks := []model.Track{}
	for i, id := range []string{"a0", "a1", "a2"} {
		row := mk(id, "Song "+string(rune('0'+i)), "Band", "Band", "Record", 10)
		row.AlbumID = "al-1"
		row.MbzAlbum = "rel-1"
		tracks = append(tracks, row)
	}
	c := mk("c0", "Guest Song", "Guest", "Various Artists", "Mix", 9)
	c.MbzRecording = "rec-1"
	tracks = append(tracks, c)
	tracks = append(tracks, mk("b0", "Other Song", "Other", "Other", "Other Record", 8))
	tracks = append(tracks, mk("z0", "", "", "", "", 7))
	return tracks
}

func TestUnitsAndPendingTracks(t *testing.T) {
	conn, _ := newYearsDB(t, fixtureTracks())
	units, err := Units(conn)
	if err != nil {
		t.Fatal(err)
	}
	if len(units) != 4 {
		t.Fatalf("units = %#v", units)
	}
	byKey := map[string]Unit{}
	for _, unit := range units {
		byKey[unit.Key] = unit
	}
	wantKeys := []string{
		"release:rel-1", "recording:rec-1",
		"release-name:other|other record", "track:z0",
	}
	for _, key := range wantKeys {
		if _, ok := byKey[key]; !ok {
			t.Fatalf("missing unit %q in %#v", key, byKey)
		}
	}
	if len(byKey["release:rel-1"].TrackIDs) != 3 || byKey["release:rel-1"].Kind != "release" {
		t.Fatalf("release unit = %#v", byKey["release:rel-1"])
	}
	if byKey["recording:rec-1"].Kind != "recording" || byKey["recording:rec-1"].MBID != "rec-1" {
		t.Fatalf("recording unit = %#v", byKey["recording:rec-1"])
	}
	if byKey["track:z0"].Kind != "track" || byKey["track:z0"].MBID != "" {
		t.Fatalf("track unit = %#v", byKey["track:z0"])
	}
	// Largest group first, then key.
	order := []string{}
	for _, unit := range units {
		order = append(order, unit.Key)
	}
	if !reflect.DeepEqual(order, []string{
		"release:rel-1", "recording:rec-1",
		"release-name:other|other record", "track:z0",
	}) {
		t.Fatalf("order = %v", order)
	}
	pending, err := PendingTrackIDs(conn)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(pending))
	for id := range pending {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if !reflect.DeepEqual(ids, []string{"a0", "a1", "a2", "b0", "c0", "z0"}) {
		t.Fatalf("pending = %v", ids)
	}
}

func TestUnitForCompilationAndFallbackArtist(t *testing.T) {
	// album_artist whitespace is truthy in Python, so it trims to "" and does
	// not fall back to the track artist.
	kind, key, mbid := UnitFor(store.TrackMissingYear{
		ID: "x", Artist: "Track", AlbumArtist: "   ", Album: "Album", Title: "T",
	})
	if kind != "recording" || key != "recording-name:track|t" || mbid != "" {
		t.Fatalf("whitespace album artist: %q %q %q", kind, key, mbid)
	}
	kind, key, mbid = UnitFor(store.TrackMissingYear{
		ID: "x", Artist: "Track", AlbumArtist: "", Album: "Album", Title: "T",
	})
	if kind != "release" || key != "release-name:track|album" || mbid != "" {
		t.Fatalf("fallback album artist: %q %q %q", kind, key, mbid)
	}
}

func TestFreshCachedUnitsAreExcluded(t *testing.T) {
	conn, _ := newYearsDB(t, fixtureTracks())
	now := Now().Unix()
	if err := store.RememberYear(conn, "release:rel-1", "rg-1", 1994, now); err != nil {
		t.Fatal(err)
	}
	units, err := Units(conn)
	if err != nil {
		t.Fatal(err)
	}
	if len(units) != 3 {
		t.Fatalf("units after cache = %#v", units)
	}
	for _, unit := range units {
		if unit.Key == "release:rel-1" {
			t.Fatal("fresh key was not excluded")
		}
	}
	pending, _ := PendingTrackIDs(conn)
	for _, id := range []string{"a0", "a1", "a2"} {
		if _, ok := pending[id]; ok {
			t.Fatalf("%s should no longer be pending", id)
		}
	}
	// A stale row is asked again.
	stale := now - int64(config.MBYearsTTLS) - 60
	if err := store.RememberYear(conn, "release:rel-1", "rg-1", 1994, stale); err != nil {
		t.Fatal(err)
	}
	units, err = Units(conn)
	if err != nil {
		t.Fatal(err)
	}
	if len(units) != 4 {
		t.Fatalf("stale units = %#v", units)
	}
}

func TestStatus(t *testing.T) {
	conn, _ := newYearsDB(t, fixtureTracks())
	status, err := Status(conn)
	if err != nil {
		t.Fatal(err)
	}
	if status.Known != 0 || status.Fallback != 0 || status.Unknown != 6 ||
		status.Total != 6 || status.Percent != 0 || status.Pending != 4 {
		t.Fatalf("initial status = %#v", status)
	}
	if _, err := store.SetMBZYears(conn, []string{"a0", "a1", "a2"}, 1994); err != nil {
		t.Fatal(err)
	}
	status, err = Status(conn)
	if err != nil {
		t.Fatal(err)
	}
	if status.Known != 3 || status.Unknown != 3 || status.Percent != 50.0 {
		t.Fatalf("after album status = %#v", status)
	}
	if _, err := store.SetMBZYears(conn, []string{"c0"}, 1991); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetMBZYears(conn, []string{"b0"}, 2003); err != nil {
		t.Fatal(err)
	}
	status, err = Status(conn)
	if err != nil {
		t.Fatal(err)
	}
	if status.Known != 5 || status.Unknown != 1 || status.Percent != 83.3 {
		t.Fatalf("after all status = %#v", status)
	}
	// Checked misses clear pending even without a year.
	now := Now().Unix()
	for _, key := range []string{"recording:rec-1", "release-name:other|other record", "track:z0"} {
		if err := store.RememberYear(conn, key, "", 0, now); err != nil {
			t.Fatal(err)
		}
	}
	status, err = Status(conn)
	if err != nil {
		t.Fatal(err)
	}
	if status.Pending != 0 {
		t.Fatalf("pending after misses = %d", status.Pending)
	}
}

func TestStatusPercentFraction(t *testing.T) {
	conn, _ := newYearsDB(t, []model.Track{
		{ID: "a", URI: "u", Title: "A", Artist: "X", FetchedAt: 1},
		{ID: "b", URI: "u", Title: "B", Artist: "X", FetchedAt: 2},
		{ID: "c", URI: "u", Title: "C", Artist: "X", FetchedAt: 3},
	})
	if _, err := store.SetMBZYears(conn, []string{"a"}, 2000); err != nil {
		t.Fatal(err)
	}
	status, err := Status(conn)
	if err != nil {
		t.Fatal(err)
	}
	if status.Percent != 33.3 {
		t.Fatalf("percent = %v", status.Percent)
	}
	if status.Pending != 2 {
		t.Fatalf("pending = %d", status.Pending)
	}
}

func TestCountUnitsMatchesUnits(t *testing.T) {
	conn, _ := newYearsDB(t, fixtureTracks())
	units, err := Units(conn)
	if err != nil {
		t.Fatal(err)
	}
	count, err := CountUnits(conn)
	if err != nil {
		t.Fatal(err)
	}
	if count != len(units) {
		t.Fatalf("CountUnits = %d, Units = %d", count, len(units))
	}
	now := Now().Unix()
	for _, key := range []string{"release:rel-1", "recording:rec-1"} {
		if err := store.RememberYear(conn, key, "", 0, now); err != nil {
			t.Fatal(err)
		}
	}
	units, err = Units(conn)
	if err != nil {
		t.Fatal(err)
	}
	count, err = CountUnits(conn)
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 || count != len(units) {
		t.Fatalf("after cache: CountUnits = %d, Units = %d, want 2", count, len(units))
	}
}

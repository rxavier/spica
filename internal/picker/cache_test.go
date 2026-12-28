package picker

import (
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/store"
)

func TestStationRuleChangesInvalidateCaches(t *testing.T) {
	dir := t.TempDir()
	oldState := config.StateDir
	config.StateDir = dir
	defer func() { config.StateDir = oldState }()
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "r", URI: "http://n/r", Title: "Rock", Artist: "A", AlbumArtist: "A", Genre: "Rock", AlbumID: "a1", Duration: 200},
		{ID: "p", URI: "http://n/p", Title: "Pop", Artist: "B", AlbumArtist: "B", Genre: "Pop", AlbumID: "a2", Duration: 200},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLabels(conn, []store.LabelPair{
		{TrackID: "r", Label: "Rock"}, {TrackID: "p", Label: "Pop"},
	}, "tag"); err != nil {
		t.Fatal(err)
	}
	lib := NewLibrary(conn)
	st := &config.Station{ID: "s", Name: "S", IncludeGenres: []string{"Rock"}, StreamSet: []string{"mp3"}}
	rows, err := lib.StationRows(st)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != "r" {
		t.Fatalf("rock rows = %v", rows)
	}
	// Mutating the same station in place must not reuse the old matcher/rows.
	st.IncludeGenres = []string{"Pop"}
	rows, err = lib.StationRows(st)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != "p" {
		t.Fatalf("pop rows after rule edit = %v", rows)
	}
	// Empty includes mean the whole library and shape follows it.
	st.IncludeGenres = nil
	sh, err := lib.ShapeOf(st)
	if err != nil {
		t.Fatal(err)
	}
	if sh.Tracks != 2 {
		t.Fatalf("shape tracks = %d, want 2", sh.Tracks)
	}
}

func TestStationCachesStayBoundedAcrossRuleEdits(t *testing.T) {
	dir := t.TempDir()
	oldState := config.StateDir
	config.StateDir = dir
	defer func() { config.StateDir = oldState }()
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "r", URI: "http://n/r", Title: "Rock", Artist: "A", AlbumArtist: "A", Genre: "Rock", AlbumID: "a1", Duration: 200},
		{ID: "p", URI: "http://n/p", Title: "Pop", Artist: "B", AlbumArtist: "B", Genre: "Pop", AlbumID: "a2", Duration: 200},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLabels(conn, []store.LabelPair{
		{TrackID: "r", Label: "Rock"}, {TrackID: "p", Label: "Pop"},
	}, "tag"); err != nil {
		t.Fatal(err)
	}
	lib := NewLibrary(conn)
	st := &config.Station{ID: "s", Name: "S", StreamSet: []string{"mp3"}}
	for i := 0; i < 10; i++ {
		want := "p"
		if i%2 == 0 {
			st.IncludeGenres = []string{"Rock"}
			want = "r"
		} else {
			st.IncludeGenres = []string{"Pop"}
		}
		rows, err := lib.StationRows(st)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].ID != want {
			t.Fatalf("iteration %d rows = %v, want %s", i, rows, want)
		}
		if _, err := lib.ShapeOf(st); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.EraBuckets(st); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.DurationCDF(st); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.TransitionScale(st); err != nil {
			t.Fatal(err)
		}
	}
	lib.mu.Lock()
	defer lib.mu.Unlock()
	for name, n := range map[string]int{
		"rows": len(lib.rowsCache), "shape": len(lib.shapeCache), "era": len(lib.eraCache),
		"duration": len(lib.durCache), "transition": len(lib.transCache), "revs": len(lib.stationRevs),
	} {
		if n != 1 {
			t.Fatalf("%s cache has %d entries, want 1", name, n)
		}
	}
}

func TestStationReadErrorsAreReturnedAndNotCached(t *testing.T) {
	dir := t.TempDir()
	oldState := config.StateDir
	config.StateDir = dir
	defer func() { config.StateDir = oldState }()
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "r", URI: "http://n/r", Title: "Rock", Artist: "A", AlbumArtist: "A", AlbumID: "a1", Duration: 200},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertLabels(conn, []store.LabelPair{{TrackID: "r", Label: "Rock"}}, "tag"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("DROP TABLE track_genres"); err != nil {
		t.Fatal(err)
	}
	lib := NewLibrary(conn)
	st := &config.Station{ID: "s", Name: "S", IncludeGenres: []string{"Rock"}, StreamSet: []string{"mp3"}}
	if _, err := lib.LabelsByTrack(); err == nil {
		t.Fatal("LabelsByTrack hid the query error")
	}
	if _, err := lib.StationRows(st); err == nil {
		t.Fatal("StationRows hid the query error")
	}
	if _, err := lib.ShapeOf(st); err == nil {
		t.Fatal("ShapeOf hid the query error")
	}
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if lib.labelsCache != nil || len(lib.rowsCache) != 0 || len(lib.shapeCache) != 0 {
		t.Fatalf("failed reads were cached: labels=%v rows=%d shape=%d",
			lib.labelsCache, len(lib.rowsCache), len(lib.shapeCache))
	}
}

func TestLibraryTagsUseSharedStoreCacheAndModelID(t *testing.T) {
	dir := t.TempDir()
	oldState := config.StateDir
	oldAnalysis := config.Analysis
	oldTagID := TaggerModelID
	config.StateDir = dir
	config.Analysis = true
	t.Cleanup(func() {
		config.StateDir = oldState
		config.Analysis = oldAnalysis
		TaggerModelID = oldTagID
	})
	conn, err := features.Connect(features.StorePath(), true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := features.SaveTags(conn, "t1", [6]float32{1, 2, 3, 4, 5, 6}, features.TagVersion("m1")); err != nil {
		t.Fatal(err)
	}
	TaggerModelID = func(string) (string, error) { return "m1", nil }
	lib := NewLibrary(nil)
	tags, err := lib.Tags()
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 1 || tags["t1"][0] != 1 {
		t.Fatalf("m1 tags = %v", tags)
	}
	if err := features.SaveTags(conn, "t2", [6]float32{2, 2, 2, 2, 2, 2}, features.TagVersion("m2")); err != nil {
		t.Fatal(err)
	}
	TaggerModelID = func(string) (string, error) { return "m2", nil }
	tags, err = lib.Tags()
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != 1 || tags["t2"][0] != 2 {
		t.Fatalf("m2 tags = %v", tags)
	}
}

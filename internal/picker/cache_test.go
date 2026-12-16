package picker

import (
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/store"
)

func TestStationRuleChangesInvalidateCaches(t *testing.T) {
	dir := t.TempDir()
	oldState := config.StateDir
	config.StateDir = dir
	defer func() { config.StateDir = oldState }()
	conn, err := navidrome.Connect(filepath.Join(dir, "index.db"))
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
	rows := lib.StationRows(st)
	if len(rows) != 1 || rows[0].ID != "r" {
		t.Fatalf("rock rows = %v", rows)
	}
	// Mutating the same station in place must not reuse the old matcher/rows.
	st.IncludeGenres = []string{"Pop"}
	rows = lib.StationRows(st)
	if len(rows) != 1 || rows[0].ID != "p" {
		t.Fatalf("pop rows after rule edit = %v", rows)
	}
	// Empty includes mean the whole library and shape follows it.
	st.IncludeGenres = nil
	if sh := lib.ShapeOf(st); sh.Tracks != 2 {
		t.Fatalf("shape tracks = %d, want 2", sh.Tracks)
	}
}

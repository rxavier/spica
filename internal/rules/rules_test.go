package rules

import (
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/store"
)

func TestLineupSemantics(t *testing.T) {
	dir := t.TempDir()
	conn, err := navidrome.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/t1", Title: "One", Artist: "A", AlbumArtist: "A", Duration: 200},
		{ID: "t2", URI: "http://n/t2", Title: "Two", Artist: "B", AlbumArtist: "B", Duration: 200},
		{ID: "short", URI: "http://n/short", Title: "Short", Artist: "C", AlbumArtist: "C", Duration: 10},
		{ID: "nouri", Title: "No URI", Artist: "D", AlbumArtist: "D", Duration: 200},
	}); err != nil {
		t.Fatal(err)
	}
	rowsFor := func(st *config.Station) []string {
		rows := RowsForStation(conn, st)
		ids := make([]string, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		return ids
	}
	// Empty line-up is the whole usable library.
	if got := rowsFor(&config.Station{ID: "s"}); len(got) != 2 || got[0] != "t1" || got[1] != "t2" {
		t.Fatalf("whole library = %v", got)
	}
	// Includes restrict; excludes subtract and win.
	if got := rowsFor(&config.Station{ID: "s", IncludeTracks: []string{"t1"}}); len(got) != 1 || got[0] != "t1" {
		t.Fatalf("include = %v", got)
	}
	if got := rowsFor(&config.Station{ID: "s", IncludeTracks: []string{"t1", "t2"}, ExcludeTracks: []string{"t2"}}); len(got) != 1 || got[0] != "t1" {
		t.Fatalf("include/exclude = %v", got)
	}
	if got := rowsFor(&config.Station{ID: "s", ExcludeTracks: []string{"t1"}}); len(got) != 1 || got[0] != "t2" {
		t.Fatalf("exclude = %v", got)
	}
	if got := rowsFor(&config.Station{ID: "s", IncludeTracks: []string{"short", "missing"}}); len(got) != 0 {
		t.Fatalf("unusable include resolved: %v", got)
	}
}

package rules

import (
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/navidrome"
	"github.com/rxavier/spica/internal/store"
)

func TestZeroDurationBoundsMeanUnset(t *testing.T) {
	dir := t.TempDir()
	conn, err := navidrome.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/t1", Title: "T", Artist: "A", AlbumArtist: "A", Duration: 200},
	}); err != nil {
		t.Fatal(err)
	}
	zero := 0
	rows, _, err := StationMatchWith(conn, &config.Station{ID: "s", Name: "S", MinDuration: &zero, MaxDuration: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("zero duration bounds filtered all rows: %v", rows)
	}
}

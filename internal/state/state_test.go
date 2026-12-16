package state

import (
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/store"
)

func TestTracksReuseConnectionAndLibraryAcrossForget(t *testing.T) {
	dir := t.TempDir()
	oldState, oldConfig := config.StateDir, config.ConfigDir
	config.StateDir = dir
	config.ConfigDir = filepath.Join(dir, "config")
	defer func() {
		Reset()
		config.StateDir, config.ConfigDir = oldState, oldConfig
	}()
	Reset()
	conn, err := Conn()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "t1", URI: "http://n/t1", Title: "Jane’s Song", Artist: "Band", AlbumID: "a1"},
	}); err != nil {
		t.Fatal(err)
	}
	if hit, err := FindTrack("Band", "Jane*s Song"); err != nil || hit == nil || hit.ID != "t1" {
		t.Fatalf("find: %v %v", hit, err)
	}
	lib1, err := Library()
	if err != nil {
		t.Fatal(err)
	}
	ForgetTracks()
	if hit, _ := FindTrack("Band", "Jane's Song"); hit == nil || hit.ID != "t1" {
		t.Fatalf("find after forget: %v", hit)
	}
	conn2, err := Conn()
	if err != nil {
		t.Fatal(err)
	}
	if conn2 != conn {
		t.Fatal("ForgetTracks opened a second DB connection")
	}
	lib2, err := Library()
	if err != nil {
		t.Fatal(err)
	}
	if lib2 != lib1 {
		t.Fatal("ForgetTracks reset the shared picker Library")
	}
}

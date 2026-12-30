package state

import (
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/store"
)

func TestTracksRefreshAcrossWALWritesAndPreferArtistMatches(t *testing.T) {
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
		{ID: "a", URI: "http://n/a", Title: "Same Song", Artist: "Alpha", AlbumID: "aa"},
	}); err != nil {
		t.Fatal(err)
	}
	if hit, err := FindTrack("Alpha", "Same Song"); err != nil || hit == nil || hit.ID != "a" {
		t.Fatalf("initial find: %v %v", hit, err)
	}
	if err := store.ReplaceTracks(conn, []model.Track{
		{ID: "a", URI: "http://n/a", Title: "Same Song", Artist: "Alpha", AlbumID: "aa"},
		{ID: "b", URI: "http://n/b", Title: "Same Song", Artist: "Beta", AlbumID: "ab"},
		{ID: "c", URI: "http://n/c", Title: "New Track", Artist: "Gamma", AlbumID: "ac"},
	}); err != nil {
		t.Fatal(err)
	}
	if hit, err := FindTrack("Beta", "Same Song"); err != nil || hit == nil || hit.ID != "b" {
		t.Fatalf("new WAL row should be visible and artist match preferred: %v %v", hit, err)
	}
	if hit, err := FindTrack("Gamma", "New Track"); err != nil || hit == nil || hit.ID != "c" {
		t.Fatalf("new track not visible without ForgetTracks: %v %v", hit, err)
	}
}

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

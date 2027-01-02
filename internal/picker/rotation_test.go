package picker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/library"
	"github.com/rxavier/spica/internal/model"
)

func TestGuardHistoriesAreSeparate(t *testing.T) {
	src := fakeGuardSource{
		artists: map[string]string{"p3": "Artist A", "p4": "Artist C", "r1": "Artist A", "r2": "Artist B"},
		albums:  map[string]string{"p3": "album-a", "r1": "album-a", "r2": "album-b"},
		shape:   Shape{TrackWindow: 48, ArtistWindow: 12},
	}
	st := &config.Station{ID: "s", Name: "S"}

	// A picker pick by Artist A, then a rotation airing by Artist B as current.
	recent := Recent{Plays: []map[string]any{
		{"id": "p3", "source": "picker"},
		{"id": "r2", "source": "fallback_rotation"},
	}}
	pickerGuards, err := GuardsFor(src, st, nil, nil, true, recent)
	if err != nil {
		t.Fatal(err)
	}
	if pickerGuards.Allows(&model.Track{ID: "p3", Artist: "Artist A", AlbumArtist: "Artist A"}) {
		t.Fatal("picker guard stopped tracking a recent pick")
	}
	if pickerGuards.Allows(&model.Track{ID: "x", Artist: "Artist B", AlbumArtist: "Artist B"}) {
		t.Fatal("picker guard failed to block the current rotation artist")
	}
	rotationGuards, err := RotationGuardsFor(src, st, nil, nil, true, recent)
	if err != nil {
		t.Fatal(err)
	}
	if !rotationGuards.Allows(&model.Track{ID: "p3", Artist: "Artist A", AlbumArtist: "Artist A", AlbumID: "album-a"}) {
		t.Fatal("rotation guard counted a picker pick in its history")
	}
	if rotationGuards.Allows(&model.Track{ID: "x", Artist: "Artist B", AlbumArtist: "Artist B"}) {
		t.Fatal("rotation guard failed to block the current track")
	}

	// A rotation airing by Artist A, then a picker pick by Artist C as current.
	recent = Recent{Plays: []map[string]any{
		{"id": "r1", "source": "fallback_rotation"},
		{"id": "p4", "source": "picker"},
	}}
	pickerGuards, err = GuardsFor(src, st, nil, nil, true, recent)
	if err != nil {
		t.Fatal(err)
	}
	if !pickerGuards.Allows(&model.Track{ID: "p3", Artist: "Artist A", AlbumArtist: "Artist A"}) {
		t.Fatal("picker guard counted an old rotation airing")
	}
	rotationGuards, err = RotationGuardsFor(src, st, nil, nil, true, recent)
	if err != nil {
		t.Fatal(err)
	}
	if rotationGuards.Allows(&model.Track{ID: "x", Artist: "Artist A", AlbumArtist: "Artist A", AlbumID: "album-a"}) {
		t.Fatal("rotation guard lost its own history")
	}
	if rotationGuards.Allows(&model.Track{ID: "y", Artist: "Artist C", AlbumArtist: "Artist C"}) {
		t.Fatal("rotation guard forgot the current picker track")
	}
	if !rotationGuards.Allows(&model.Track{ID: "z", Artist: "Artist D", AlbumArtist: "Artist D"}) {
		t.Fatal("rotation guard over-blocked an unrelated artist")
	}

	// A rotation airing marked as the listener-join boundary counts for picker
	// hard guards like a picker airing.
	recent = Recent{Plays: []map[string]any{
		{"id": "r1", "source": "fallback_rotation", "boundary": true},
		{"id": "p4", "source": "picker"},
	}}
	pickerGuards, err = GuardsFor(src, st, nil, nil, true, recent)
	if err != nil {
		t.Fatal(err)
	}
	if pickerGuards.Allows(&model.Track{ID: "p3", Artist: "Artist A", AlbumArtist: "Artist A"}) {
		t.Fatal("picker guard ignored the boundary rotation track")
	}
	if pickerGuards.Allows(&model.Track{ID: "r1", Artist: "Artist A", AlbumArtist: "Artist A"}) {
		t.Fatal("picker guard ignored the boundary rotation track id")
	}
}

func TestLiveHistoryIgnoresOffAirRowsExceptBoundary(t *testing.T) {
	dir := t.TempDir()
	oldState := config.StateDir
	config.StateDir = dir
	t.Cleanup(func() { config.StateDir = oldState })
	conn, err := library.Connect(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	lib := NewLibrary(conn)
	st := &config.Station{ID: "s", Name: "S"}
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.HistoryFile(), []byte(
		`{"t":"2027-01-01T00:00:00Z","id":"live1","source":"picker","why":"Ranker"}`+"\n"+
			`{"t":"2027-01-01T00:01:00Z","id":"air1","source":"picker","why":"Ranker","offair":true}`+"\n"+
			`{"t":"2027-01-01T00:02:00Z","id":"live2","source":"picker","why":"Ranker"}`+"\n"+
			`{"t":"2027-01-01T00:03:00Z","id":"air2","source":"fallback_rotation","why":"","offair":true,"boundary":true}`+"\n"+
			`{"t":"2027-01-01T00:04:00Z","id":"live3","source":"picker","why":"Ranker","artist":"A"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recent := lib.ReadRecent(st, nil, []string{}, 10)
	var ids []string
	for _, entry := range recent.Plays {
		ids = append(ids, entryID(entry))
	}
	if len(ids) != 4 || ids[0] != "live1" || ids[1] != "live2" || ids[2] != "air2" || ids[3] != "live3" {
		t.Fatalf("live guard history = %v, want live rows plus boundary", ids)
	}
	guards, err := GuardsFor(lib, st, nil, nil, true, recent)
	if err != nil {
		t.Fatal(err)
	}
	if !guards.IDs["air2"] {
		t.Fatal("boundary off-air row did not enter live guards")
	}
	if guards.IDs["air1"] {
		t.Fatal("non-boundary off-air row entered live guards")
	}
	budget := lib.ReadRecentRotation(st, 10)
	ids = nil
	for _, entry := range budget.Plays {
		ids = append(ids, entryID(entry))
	}
	if len(ids) != 4 || ids[2] != "air2" || ids[3] != "live3" {
		t.Fatalf("live rotation guard history = %v", ids)
	}
}

func TestRotationTrackUsesPoolOrderAndRelaxesLikePicker(t *testing.T) {
	src := fakeGuardSource{
		artists: map[string]string{"t0": "Z", "t1": "A", "t2": "A", "t3": "B"},
		albums:  map[string]string{"t0": "alb-z", "t1": "alb-a", "t2": "alb-a2", "t3": "alb-b"},
		shape:   Shape{TrackWindow: 48, ArtistWindow: 12},
	}
	st := &config.Station{ID: "s", Name: "S"}
	shape := Shape{TrackWindow: 48, ArtistWindow: 12}
	recent := Recent{Plays: []map[string]any{
		{"id": "t1", "source": "fallback_rotation"},
		{"id": "t0", "source": "fallback_rotation"},
	}}
	ordered := []*model.Track{
		{ID: "t2", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a2"},
		{ID: "t3", Artist: "B", AlbumArtist: "B", AlbumID: "alb-b"},
	}
	got, err := RotationTrack(src, st, shape, ordered, recent)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.ID != "t3" {
		t.Fatalf("rotation picked %+v, want first allowed pool track t3", got)
	}

	// Album adjacency blocks the current album before the artist window relaxes.
	recent = Recent{Plays: []map[string]any{
		{"id": "t0", "source": "fallback_rotation"},
	}}
	ordered = []*model.Track{
		{ID: "t1", Artist: "C", AlbumArtist: "C", AlbumID: "alb-z"},
		{ID: "t3", Artist: "D", AlbumArtist: "D", AlbumID: "alb-b"},
	}
	got, err = RotationTrack(src, st, shape, ordered, recent)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.ID != "t3" {
		t.Fatalf("album adjacency picked %+v, want t3", got)
	}

	// When nothing passes, the ladder relaxes the artist window but keeps the
	// current track blocked.
	recent = Recent{
		Plays:  []map[string]any{{"id": "t1", "source": "fallback_rotation"}, {"id": "t0", "source": "fallback_rotation"}},
		Queued: []string{"t0"},
	}
	ordered = []*model.Track{
		{ID: "t0", Artist: "Z", AlbumArtist: "Z", AlbumID: "alb-z"},
		{ID: "t2", Artist: "A", AlbumArtist: "A", AlbumID: "alb-a2"},
	}
	got, err = RotationTrack(src, st, shape, ordered, recent)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.ID != "t2" {
		t.Fatalf("relaxed rotation picked %+v, want t2", got)
	}
}

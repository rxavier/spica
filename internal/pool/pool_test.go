package pool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/subsonic"
)

func TestOrderKeepsAlbumAndArtistSpacing(t *testing.T) {
	rows := make([]*model.Track, 0, 12)
	for i := 0; i < 12; i++ {
		rows = append(rows, &model.Track{
			ID: string(rune('a' + i)), Artist: string(rune('A' + i%6)),
			AlbumArtist: string(rune('A' + i%6)),
			AlbumID:     string(rune('x' + i%4)),
			URI:         "http://n/" + string(rune('a'+i)),
		})
	}
	st := &config.Station{ID: "s", Name: "S"}
	got := Order(st, rows, 42, nil, "", 3)
	if len(got) != len(rows) {
		t.Fatalf("got %d rows", len(got))
	}
	lastAlbum, lastArtist := "", ""
	for _, r := range got {
		if r.AlbumID != "" && r.AlbumID == lastAlbum {
			t.Fatalf("same album adjacent: %s", r.AlbumID)
		}
		if r.AlbumArtist != "" && r.AlbumArtist == lastArtist {
			t.Fatalf("same artist adjacent: %s", r.AlbumArtist)
		}
		lastAlbum, lastArtist = r.AlbumID, r.AlbumArtist
	}
	again := Order(st, rows, 42, nil, "", 3)
	for i := range got {
		if got[i].ID != again[i].ID {
			t.Fatalf("order not deterministic for salt")
		}
	}
}

func TestDisableAutocueMarksExistingPoolOnce(t *testing.T) {
	oldState := config.StateDir
	config.StateDir = t.TempDir()
	defer func() { config.StateDir = oldState }()
	st := &config.Station{ID: "s", Name: "S"}
	if err := os.MkdirAll(filepath.Dir(st.PoolFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`annotate:liq_amplify="-2.0 dB":http://n/rest/stream?id=one`,
		`http://n/rest/stream?id=two`,
	}
	if err := os.WriteFile(st.PoolFile(), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	DisableAutocue([]*config.Station{st})
	data, err := os.ReadFile(st.PoolFile())
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(got) != 2 {
		t.Fatalf("got %d lines: %v", len(got), got)
	}
	for i, line := range got {
		if !strings.Contains(line, `liq_disable_autocue="1"`) {
			t.Fatalf("line %d not marked: %q", i, line)
		}
	}
	if subsonic.SongID(got[0]) != "one" || subsonic.SongID(got[1]) != "two" {
		t.Fatalf("ids changed: %v", got)
	}
	if !strings.Contains(got[0], `liq_amplify="-2.0 dB"`) {
		t.Fatalf("gain annotation lost: %q", got[0])
	}
	before := string(data)
	DisableAutocue([]*config.Station{st})
	after, err := os.ReadFile(st.PoolFile())
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != before {
		t.Fatalf("second pass changed the pool:\n%s", after)
	}
}

package pool

import (
	"testing"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/model"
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

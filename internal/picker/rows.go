package picker

import (
	"github.com/rxavier/spica/internal/gain"
	"github.com/rxavier/spica/internal/model"
)

// Full turns an index row into the Track the mixer is handed, with static gain
// from the track's integrated loudness (LUFS).
func Full(row *model.Track, lufs *float64) *model.Track {
	out := *row
	out.URI = gain.Annotate(row.URI, lufs)
	if out.AlbumArtist == "" {
		out.AlbumArtist = out.Artist
	}
	return &out
}

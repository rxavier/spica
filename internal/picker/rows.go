package picker

import (
	"github.com/rxavier/spica/internal/gain"
	"github.com/rxavier/spica/internal/model"
)

// Full turns an index row into the Track the mixer is handed, with static gain
// from the track's loudness measurement.
func Full(row *model.Track, m *gain.Measurement) *model.Track {
	out := *row
	out.URI = gain.Annotate(row.URI, m)
	if out.AlbumArtist == "" {
		out.AlbumArtist = out.Artist
	}
	return &out
}

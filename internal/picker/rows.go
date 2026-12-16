package picker

import (
	"github.com/rxavier/spica/internal/gain"
	"github.com/rxavier/spica/internal/model"
)

// Full turns an index row into the Track the mixer is handed, with static gain.
func Full(row *model.Track, replayGain *float64) *model.Track {
	out := *row
	out.URI = gain.Annotate(row.URI, replayGain)
	if out.AlbumArtist == "" {
		out.AlbumArtist = out.Artist
	}
	return &out
}

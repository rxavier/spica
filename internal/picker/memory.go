package picker

import (
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/names"
)

const ReadPicks = 80

// Recent is the play ledger slice and the queued picks, read once per pick.
type Recent struct {
	Plays  []map[string]any
	Queued []string
}

func IsPick(entry map[string]any) bool {
	source, _ := entry["source"].(string)
	return source == "" || source == "dj"
}

func (r Recent) Picks() []map[string]any {
	out := make([]map[string]any, 0, len(r.Plays))
	for _, entry := range r.Plays {
		if IsPick(entry) {
			out = append(out, entry)
		}
	}
	return out
}

// Guards is the live exclusion set.
type Guards struct {
	IDs     map[string]bool
	Artists map[string]bool
	Albums  map[string]bool
}

func (g Guards) Allows(row *model.Track) bool {
	if g.IDs[row.ID] {
		return false
	}
	name := row.AlbumArtist
	if name == "" {
		name = row.Artist
	}
	key := names.NameKey(name)
	if key != "" && g.Artists[key] {
		return false
	}
	if len(g.Albums) > 0 && row.AlbumID != "" && g.Albums[row.AlbumID] {
		return false
	}
	return true
}

// GuardSources supplies the index lookups guards need.
type GuardSources interface {
	ArtistsByIDs(ids []string) (map[string]string, error)
	AlbumOf(trackID string) (string, error)
	ShapeOf(station *config.Station) Shape
}

// GuardsFor builds the exclusion set from an already-read Recent.
func GuardsFor(src GuardSources, station *config.Station, trackPicks, artistPicks *int, albums bool, recent Recent) (Guards, error) {
	shape := src.ShapeOf(station)
	tp, ap := shape.TrackWindow, shape.ArtistWindow
	if trackPicks != nil {
		tp = *trackPicks
	}
	if artistPicks != nil {
		ap = *artistPicks
	}
	plays := recent.Plays
	queued := recent.Queued
	var current map[string]any
	if len(plays) > 0 {
		current = plays[len(plays)-1]
	}
	allPicks := make([]map[string]any, 0)
	for _, e := range plays {
		if IsPick(e) {
			allPicks = append(allPicks, e)
		}
	}
	picksBefore := allPicks
	if current != nil && IsPick(current) && len(allPicks) > 0 {
		picksBefore = allPicks[:len(allPicks)-1]
	}
	blockedIDs := map[string]bool{}
	if tp > 0 {
		start := len(allPicks) - tp
		if start < 0 {
			start = 0
		}
		for _, e := range allPicks[start:] {
			if id := entryID(e); id != "" {
				blockedIDs[id] = true
			}
		}
	}
	if current != nil {
		if id := entryID(current); id != "" {
			blockedIDs[id] = true
		}
	}
	for _, id := range queued {
		if id != "" {
			blockedIDs[id] = true
		}
	}

	artistIDs := make([]string, 0)
	if ap > 0 {
		start := len(picksBefore) - ap
		if start < 0 {
			start = 0
		}
		for _, e := range picksBefore[start:] {
			artistIDs = append(artistIDs, entryID(e))
		}
	}
	if current != nil {
		if id := entryID(current); id != "" {
			artistIDs = append(artistIDs, id)
		}
	}
	artistIDs = append(artistIDs, queued...)
	known := make([]string, 0, len(artistIDs))
	for _, id := range artistIDs {
		if id != "" {
			known = append(known, id)
		}
	}
	nameByID := map[string]string{}
	if len(known) > 0 {
		var err error
		nameByID, err = src.ArtistsByIDs(known)
		if err != nil {
			return Guards{}, err
		}
	}
	blockedArtists := map[string]bool{}
	for _, name := range nameByID {
		if key := names.NameKey(name); key != "" {
			blockedArtists[key] = true
		}
	}
	if current != nil {
		cid := entryID(current)
		if nameByID[cid] == "" {
			if fallback := names.NameKey(jsonval.MapString(current, "artist")); fallback != "" {
				blockedArtists[fallback] = true
			}
		}
	}
	blockedAlbums := map[string]bool{}
	if albums {
		if current != nil {
			if id := entryID(current); id != "" {
				album, err := src.AlbumOf(id)
				if err != nil {
					return Guards{}, err
				}
				if album != "" {
					blockedAlbums[album] = true
				}
			}
		}
		if len(queued) > 0 {
			album, err := src.AlbumOf(queued[0])
			if err != nil {
				return Guards{}, err
			}
			if album != "" {
				blockedAlbums[album] = true
			}
		}
	}
	return Guards{IDs: blockedIDs, Artists: blockedArtists, Albums: blockedAlbums}, nil
}

func entryID(e map[string]any) string {
	return jsonval.MapString(e, "id")
}

const EscapeMinCandidates = 40

func keepAtLeast(rows []*model.Track) int {
	n := len(rows) / 3
	if n > EscapeMinCandidates {
		n = EscapeMinCandidates
	}
	if n < 1 {
		n = 1
	}
	return n
}

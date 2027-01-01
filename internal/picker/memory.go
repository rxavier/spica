package picker

import (
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/ledger"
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
	return source == "" || source == ledger.SourcePicker
}

// IsRotation reports a fallback-rotation airing, which has its own guard
// history separate from picker picks.
func IsRotation(entry map[string]any) bool {
	source, _ := entry["source"].(string)
	return source == ledger.SourceRotation
}

// IsSkipped reports an admin-skipped play. It stays in the ledger for guards
// and audit, but never enters the ranking context.
func IsSkipped(entry map[string]any) bool {
	return jsonval.Truthy(entry["skipped"])
}

// IsBoundary reports the play that was on air when a listener joined. It counts
// for picker hard guards like a picker airing, but not for soft penalties.
func IsBoundary(entry map[string]any) bool {
	return jsonval.Truthy(entry["boundary"])
}

// IsRuntimeAiring marks a history entry projected from the runtime snapshot.
// Runtime airings participate in all-origin hard guards regardless of origin.
func IsRuntimeAiring(entry map[string]any) bool {
	return jsonval.Truthy(entry["runtime_airing"])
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

// RankingPicks returns the picks that may inform ranking, oldest first.
func (r Recent) RankingPicks() []map[string]any {
	picks := r.Picks()
	out := picks[:0]
	for _, entry := range picks {
		if !IsSkipped(entry) {
			out = append(out, entry)
		}
	}
	return out
}

// LatestPlay returns the newest non-skipped play, if any.
func (r Recent) LatestPlay() map[string]any {
	for i := len(r.Plays) - 1; i >= 0; i-- {
		if !IsSkipped(r.Plays[i]) {
			return r.Plays[i]
		}
	}
	return nil
}

// WithSkipped clones the play slice marking the given ids skipped in memory,
// so a skip pick can be computed before the history ledger is rewritten.
func (r Recent) WithSkipped(ids map[string]bool) Recent {
	if len(ids) == 0 {
		return r
	}
	plays := make([]map[string]any, len(r.Plays))
	for i, entry := range r.Plays {
		if !ids[entryID(entry)] {
			plays[i] = entry
			continue
		}
		copied := make(map[string]any, len(entry)+1)
		for k, v := range entry {
			copied[k] = v
		}
		copied["skipped"] = true
		plays[i] = copied
	}
	r.Plays = plays
	return r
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
	ShapeOf(station *config.Station) (Shape, error)
}

// GuardsFor builds the picker's exclusion set from an already-read Recent.
// Fallback-rotation airings are transport and do not enter the pick windows;
// the listener-join boundary entry does, even when it came from rotation.
func GuardsFor(src GuardSources, station *config.Station, trackPicks, artistPicks *int, albums bool, recent Recent) (Guards, error) {
	return guardsFor(src, station, trackPicks, artistPicks, albums, recent,
		func(entry map[string]any) bool { return IsPick(entry) || IsBoundary(entry) || IsRuntimeAiring(entry) })
}

// RotationGuardsFor builds the rotation's exclusion set from an already-read
// Recent. Picker picks do not enter the rotation windows; the current track and
// queued tracks are still blocked regardless of source.
func RotationGuardsFor(src GuardSources, station *config.Station, trackPicks, artistPicks *int, albums bool, recent Recent) (Guards, error) {
	return guardsFor(src, station, trackPicks, artistPicks, albums, recent,
		func(entry map[string]any) bool { return IsRotation(entry) || IsRuntimeAiring(entry) })
}

func guardsFor(src GuardSources, station *config.Station, trackPicks, artistPicks *int, albums bool, recent Recent, trackedEntry func(map[string]any) bool) (Guards, error) {
	shape, err := src.ShapeOf(station)
	if err != nil {
		return Guards{}, err
	}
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
		if trackedEntry(e) {
			allPicks = append(allPicks, e)
		}
	}
	picksBefore := allPicks
	if current != nil && trackedEntry(current) && len(allPicks) > 0 {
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

	type pickRef struct {
		id   string
		dist int
	}
	refs := make([]pickRef, 0)
	artistIDs := make([]string, 0)
	if ap > 0 {
		start := len(picksBefore) - ap
		if start < 0 {
			start = 0
		}
		for i := start; i < len(picksBefore); i++ {
			id := entryID(picksBefore[i])
			if id == "" {
				continue
			}
			refs = append(refs, pickRef{id: id, dist: len(picksBefore) - 1 - i})
			artistIDs = append(artistIDs, id)
		}
	}
	alwaysIDs := make([]string, 0, 1+len(queued))
	if current != nil {
		if id := entryID(current); id != "" {
			alwaysIDs = append(alwaysIDs, id)
			artistIDs = append(artistIDs, id)
		}
	}
	for _, id := range queued {
		if id != "" {
			alwaysIDs = append(alwaysIDs, id)
			artistIDs = append(artistIDs, id)
		}
	}
	nameByID := map[string]string{}
	if len(artistIDs) > 0 {
		var err error
		nameByID, err = src.ArtistsByIDs(artistIDs)
		if err != nil {
			return Guards{}, err
		}
	}
	blockedArtists := map[string]bool{}
	weighted := station != nil && station.WeightArtistsByCatalogVal
	for _, ref := range refs {
		key := names.NameKey(nameByID[ref.id])
		if key == "" {
			continue
		}
		if weighted && ref.dist >= shape.ArtistCooldown(key, ap) {
			continue
		}
		blockedArtists[key] = true
	}
	for _, id := range alwaysIDs {
		if key := names.NameKey(nameByID[id]); key != "" {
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

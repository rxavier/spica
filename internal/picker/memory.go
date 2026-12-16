package picker

import (
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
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
	ArtistsByIDs(ids []string) map[string]string
	AlbumOf(trackID string) string
	ShapeOf(station *config.Station) Shape
}

// GuardsFor builds the exclusion set from an already-read Recent.
func GuardsFor(src GuardSources, station *config.Station, trackPicks, artistPicks *int, albums bool, recent Recent) Guards {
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
		nameByID = src.ArtistsByIDs(known)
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
			if fallback := names.NameKey(entryString(current, "artist")); fallback != "" {
				blockedArtists[fallback] = true
			}
		}
	}
	blockedAlbums := map[string]bool{}
	if albums {
		if current != nil {
			if id := entryID(current); id != "" {
				if album := src.AlbumOf(id); album != "" {
					blockedAlbums[album] = true
				}
			}
		}
		if len(queued) > 0 {
			if album := src.AlbumOf(queued[0]); album != "" {
				blockedAlbums[album] = true
			}
		}
	}
	return Guards{IDs: blockedIDs, Artists: blockedArtists, Albums: blockedAlbums}
}

func entryID(e map[string]any) string {
	return entryString(e, "id")
}

func entryString(e map[string]any, key string) string {
	if v, ok := e[key]; ok && v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// --- year escape ---

type escapeState struct {
	Pick       int
	LastEscape int
	Center     *float64
	Until      int
	Fired      bool
}

var (
	escapeMu     sync.Mutex
	escapeStates = map[string]*escapeState{}
)

const (
	EscapeWindow        = 6
	EscapeMinKnown      = 4
	EscapeHold          = 2
	EscapeMinCandidates = 40
)

func ResetYearEscape(stationID string) {
	escapeMu.Lock()
	defer escapeMu.Unlock()
	if stationID == "" {
		escapeStates = map[string]*escapeState{}
	} else {
		delete(escapeStates, stationID)
	}
}

func escapeFor(stationID string) *escapeState {
	st := escapeStates[stationID]
	if st == nil {
		st = &escapeState{LastEscape: -1000000000, Until: -1}
		escapeStates[stationID] = st
	}
	return st
}

func YearEscapeFired(stationID string) bool {
	escapeMu.Lock()
	defer escapeMu.Unlock()
	st := escapeStates[stationID]
	return st != nil && st.Fired
}

func AllowedSpan(n int, shape Shape) (int, bool) {
	switch n {
	case 3:
		return 0, true
	case 4:
		return shape.EscapeShort, true
	case 6:
		return shape.EscapeLong, true
	}
	return 0, false
}

func median(values []int) float64 {
	if len(values) == 0 {
		return 0
	}
	copied := append([]int(nil), values...)
	for i := 1; i < len(copied); i++ {
		for j := i; j > 0 && copied[j] < copied[j-1]; j-- {
			copied[j], copied[j-1] = copied[j-1], copied[j]
		}
	}
	n := len(copied)
	if n%2 == 1 {
		return float64(copied[n/2])
	}
	return (float64(copied[n/2-1]) + float64(copied[n/2])) / 2
}

// RecentPickYears returns effective years of the newest window picks, 0 when unknown.
func RecentPickYears(picks []map[string]any, lookup func([]string) map[string]*model.Track, window int) []int {
	if window <= 0 {
		window = EscapeWindow
	}
	if len(picks) > window {
		picks = picks[len(picks)-window:]
	}
	ids := make([]string, 0, len(picks))
	for _, e := range picks {
		ids = append(ids, entryID(e))
	}
	filtered := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			filtered = append(filtered, id)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	byID := lookup(filtered)
	out := make([]int, 0, len(filtered))
	for _, id := range filtered {
		row := byID[id]
		if row == nil {
			out = append(out, 0)
			continue
		}
		out = append(out, EffectiveYear(row))
	}
	return out
}

func outside(rows []*model.Track, center float64, radius int, includeUnknown bool) []*model.Track {
	out := make([]*model.Track, 0, len(rows))
	for _, row := range rows {
		year := EffectiveYear(row)
		if year <= 0 {
			if includeUnknown {
				out = append(out, row)
			}
		} else {
			diff := float64(year) - center
			if diff < 0 {
				diff = -diff
			}
			if diff > float64(radius) {
				out = append(out, row)
			}
		}
	}
	return out
}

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

// ApplyYearEscape filters rows to leave the current era when the trigger fires.
func ApplyYearEscape(station *config.Station, shape Shape, rows []*model.Track, recent Recent,
	lookup func([]string) map[string]*model.Track, enabled bool) []*model.Track {
	if !enabled || len(rows) == 0 {
		return rows
	}
	escapeMu.Lock()
	defer escapeMu.Unlock()
	st := escapeFor(station.ID)
	now := st.Pick
	st.Pick++
	keep := keepAtLeast(rows)
	st.Fired = false
	radiiSet := map[int]bool{}
	for _, r := range []int{shape.EscapeRadius, 8, 6, 4, 2} {
		if r <= shape.EscapeRadius {
			radiiSet[r] = true
		}
	}
	radii := make([]int, 0, len(radiiSet))
	for r := range radiiSet {
		radii = append(radii, r)
	}
	for i := 1; i < len(radii); i++ {
		for j := i; j > 0 && radii[j] > radii[j-1]; j-- {
			radii[j], radii[j-1] = radii[j-1], radii[j]
		}
	}
	if now < st.Until && st.Center != nil {
		for _, radius := range radii {
			out := outside(rows, *st.Center, radius, false)
			if len(out) >= keep {
				return out
			}
		}
		out := outside(rows, *st.Center, 2, true)
		if len(out) >= keep {
			return out
		}
		return rows
	}
	if now-st.LastEscape < shape.EscapeCooldown {
		return rows
	}
	years := RecentPickYears(recent.Picks(), lookup, EscapeWindow)
	var center *float64
	for _, n := range []int{3, 4, 6} {
		span, ok := AllowedSpan(n, shape)
		if !ok || len(years) < n {
			continue
		}
		suffix := years[len(years)-n:]
		known := make([]int, 0, len(suffix))
		for _, y := range suffix {
			if y > 0 {
				known = append(known, y)
			}
		}
		minKnown := n
		if EscapeMinKnown < minKnown {
			minKnown = EscapeMinKnown
		}
		if len(known) < minKnown {
			continue
		}
		minY, maxY := known[0], known[0]
		for _, y := range known[1:] {
			if y < minY {
				minY = y
			}
			if y > maxY {
				maxY = y
			}
		}
		if maxY-minY <= span {
			c := median(known)
			center = &c
			break
		}
	}
	if center == nil {
		return rows
	}
	for _, radius := range radii {
		out := outside(rows, *center, radius, false)
		if len(out) >= keep {
			st.LastEscape = now
			st.Center = center
			st.Until = now + EscapeHold
			st.Fired = true
			return out
		}
	}
	out := outside(rows, *center, 2, true)
	if len(out) >= keep {
		st.LastEscape = now
		st.Center = center
		st.Until = now + EscapeHold
		st.Fired = true
		return out
	}
	return rows
}

// AgeSeconds is a small helper used by presence/heartbeat style rules.
func AgeSeconds(t time.Time) float64 { return time.Since(t).Seconds() }

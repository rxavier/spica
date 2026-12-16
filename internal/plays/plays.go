// Package plays records what aired: one line from the mixer's now file is one
// airing, while a station without a now file observes Icecast titles once per
// change. The lookup of a library row is injected so this package has no hard
// dependency on the store/picker packages.
package plays

import (
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/names"
	"github.com/rxavier/spica/internal/queue"
)

// TrackInfo is the part of a library row plays needs to record an airing.
type TrackInfo struct {
	ID     string
	Title  string
	Artist string
}

// TrackLookup resolves an Icecast/now-file artist and title to a library row.
type TrackLookup interface {
	FindTrack(artist, title string) (TrackInfo, bool)
}

// LookupFunc adapts a function to TrackLookup.
type LookupFunc func(artist, title string) (TrackInfo, bool)

// FindTrack implements TrackLookup.
func (f LookupFunc) FindTrack(artist, title string) (TrackInfo, bool) {
	return f(artist, title)
}

// OnError reports ledger write failures; nil logs through the standard logger.
var OnError func(error)

func reportErr(err error) {
	if err == nil {
		return
	}
	if OnError != nil {
		OnError(err)
		return
	}
	log.Printf("plays: ledger write failed: %v", err)
}

var (
	lookupMu sync.RWMutex
	lookup   TrackLookup
)

// SetLookup installs the library lookup used by Record and Observe.
func SetLookup(l TrackLookup) {
	lookupMu.Lock()
	lookup = l
	lookupMu.Unlock()
}

// SetLookupFunc installs a lookup function.
func SetLookupFunc(f func(artist, title string) (TrackInfo, bool)) {
	SetLookup(LookupFunc(f))
}

func findTrack(artist, title string) (TrackInfo, bool) {
	lookupMu.RLock()
	l := lookup
	lookupMu.RUnlock()
	if l == nil {
		return TrackInfo{}, false
	}
	return l.FindTrack(artist, title)
}

var (
	observedMu sync.Mutex
	observed   = make(map[string]string)
)

// ResetObserved forgets the Icecast-only observed titles (a test hook).
func ResetObserved() {
	observedMu.Lock()
	observed = make(map[string]string)
	observedMu.Unlock()
}

func keyFor(artist, title string) string {
	return names.Norm(artist + " " + title)
}

func recordResolved(st *config.Station, raw string) {
	artist, song := queue.SplitTitle(raw)
	titleForLookup := song
	if titleForLookup == "" {
		titleForLookup = raw
	}
	row, found := findTrack(artist, titleForLookup)
	rowID := ""
	rowTitle := ""
	rowArtist := ""
	if found {
		rowID = row.ID
		rowTitle = row.Title
		rowArtist = row.Artist
	}
	why := ledger.ReasonFor(st, rowID, titleForLookup)
	title := song
	if found {
		title = rowTitle
	}
	if title == "" {
		title = raw
	}
	artistOut := artist
	if found {
		artistOut = rowArtist
	}
	source := "fallback_rotation"
	if why != "" {
		source = "dj"
	}
	reportErr(queue.Record(st, rowID, title, artistOut, source, why))
}

// Record records one airing from one line of the mixer's now file.
func Record(st *config.Station, rawTitle string) {
	raw := strings.TrimSpace(rawTitle)
	if raw == "" || strings.Contains(raw, "://") {
		return
	}
	recordResolved(st, raw)
}

// RecordTrack records an airing when the caller already resolved the track. A nil
// source auto-detects whether the picker chose it (dj) or it came from the
// fallback rotation.
func RecordTrack(st *config.Station, trackID, title, artist string, source *string, why string) {
	if source == nil {
		why = ledger.ReasonFor(st, trackID, title)
		if why != "" {
			s := "dj"
			source = &s
		} else {
			s := "fallback_rotation"
			source = &s
		}
	}
	reportErr(queue.Record(st, trackID, title, artist, *source, why))
}

// Observe records a title seen on Icecast once per change, for a station without
// a now file. The first observation is seeded from the newest ledger entry.
func Observe(st *config.Station, rawTitle string) {
	raw := strings.TrimSpace(rawTitle)
	if raw == "" || strings.Contains(raw, "://") {
		return
	}
	artist, song := queue.SplitTitle(raw)
	key := keyFor(artist, song)
	observedMu.Lock()
	lastKey, seen := observed[st.ID]
	if !seen {
		last := queue.Recent(st, 1)
		if len(last) > 0 {
			entry := last[len(last)-1]
			lastKey = keyFor(anyString(entry["artist"]), anyString(entry["title"]))
		} else {
			lastKey = ""
		}
		observed[st.ID] = lastKey
	}
	if lastKey == key {
		observedMu.Unlock()
		return
	}
	observed[st.ID] = key
	observedMu.Unlock()
	recordResolved(st, raw)
}

func anyString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

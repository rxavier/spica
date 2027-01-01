// Package plays records what aired: one line from the mixer's now file is one
// airing, while a station without a now file observes Icecast titles once per
// change. The lookup of a library row is injected so this package has no hard
// dependency on the store/picker packages.
package plays

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/names"
	"github.com/rxavier/spica/internal/queue"
)

// TrackInfo is the part of a library row plays needs to record an airing.
type TrackInfo struct {
	ID     string
	Title  string
	Artist string
}

// TrackLookup resolves a now-file track id, or an Icecast/now-file artist and
// title, to a library row.
type TrackLookup interface {
	FindTrack(artist, title string) (TrackInfo, bool, error)
	FindTrackByID(id string) (TrackInfo, bool, error)
}

// LookupFuncs adapts title and exact-id lookup functions to TrackLookup.
type LookupFuncs struct {
	ByTitle func(artist, title string) (TrackInfo, bool, error)
	ByID    func(id string) (TrackInfo, bool, error)
}

// FindTrack implements TrackLookup.
func (l LookupFuncs) FindTrack(artist, title string) (TrackInfo, bool, error) {
	return l.ByTitle(artist, title)
}

// FindTrackByID implements TrackLookup.
func (l LookupFuncs) FindTrackByID(id string) (TrackInfo, bool, error) {
	return l.ByID(id)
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

func findTrack(artist, title string) (TrackInfo, bool, error) {
	lookupMu.RLock()
	l := lookup
	lookupMu.RUnlock()
	if l == nil {
		return TrackInfo{}, false, nil
	}
	return l.FindTrack(artist, title)
}

func findTrackByID(id string) (TrackInfo, bool, error) {
	if id == "" {
		return TrackInfo{}, false, nil
	}
	lookupMu.RLock()
	l := lookup
	lookupMu.RUnlock()
	if l == nil {
		return TrackInfo{}, false, nil
	}
	return l.FindTrackByID(id)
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

func recordResolved(st *config.Station, raw string) error {
	nowID, artist, song := queue.SplitNowLine(raw)
	titleForLookup := song
	if titleForLookup == "" {
		titleForLookup = raw
	}
	rowID := ""
	rowTitle := ""
	rowArtist := ""
	found := false
	if nowID != "" {
		row, ok, err := findTrackByID(nowID)
		if err != nil {
			return fmt.Errorf("lookup track %s: %w", nowID, err)
		}
		rowID = nowID
		if ok {
			rowID, rowTitle, rowArtist, found = row.ID, row.Title, row.Artist, true
		}
	} else {
		row, ok, err := findTrack(artist, titleForLookup)
		if err != nil {
			return fmt.Errorf("lookup track %q: %w", titleForLookup, err)
		}
		if ok {
			rowID, rowTitle, rowArtist, found = row.ID, row.Title, row.Artist, true
		}
	}
	why, err := ledger.ReasonForE(st, rowID, titleForLookup)
	if err != nil {
		return err
	}
	title := song
	if found {
		title = rowTitle
	}
	if title == "" {
		title = queue.WithoutNowID(raw)
	}
	artistOut := artist
	if found {
		artistOut = rowArtist
	}
	source := ledger.SourceRotation
	if why != "" {
		source = ledger.SourcePicker
	}
	if err := queue.Record(st, rowID, title, artistOut, source, why); err != nil {
		return err
	}
	return directive.AdvanceForAiring(st, rowID, title)
}

// Record records one airing from one line of the mixer's now file.
func Record(st *config.Station, rawTitle string) {
	raw := strings.TrimSpace(rawTitle)
	if raw == "" || strings.Contains(raw, "://") {
		return
	}
	if err := recordResolved(st, raw); err != nil {
		reportErr(err)
	}
}

// SyncNow consumes the mixer's newly stamped now lines and records them. On a
// fresh station with an existing now file, the current tail is recorded first
// so the first observed track is not mistaken for an old airing. Callers that
// also mutate skip/directive state must hold state.LockStation.
func SyncNow(st *config.Station) error {
	if _, err := os.Stat(st.NowFile()); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	fresh := mixer.NowLines(st)
	var errs []error
	for _, line := range fresh {
		raw := strings.TrimSpace(line)
		if raw == "" || strings.Contains(raw, "://") {
			continue
		}
		if err := recordResolved(st, raw); err != nil {
			errs = append(errs, err)
		}
	}
	tail := strings.TrimSpace(mixer.NowTail(st))
	if tail != "" && !strings.Contains(tail, "://") {
		recent, err := queue.RecentE(st, 1)
		if err != nil {
			errs = append(errs, err)
		} else if !historyMatchesTail(recent, tail) {
			if err := recordResolved(st, tail); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func historyMatchesTail(entries []map[string]any, tail string) bool {
	if len(entries) == 0 {
		return false
	}
	last := entries[len(entries)-1]
	id, artist, title := queue.SplitNowLine(tail)
	if id != "" {
		return jsonval.MapString(last, "id") == id
	}
	lastKey := names.Norm(jsonval.MapString(last, "artist") + " " + jsonval.MapString(last, "title"))
	return lastKey == names.Norm(artist+" "+title)
}

// RecordTrack records an airing when the caller already resolved the track. A nil
// source auto-detects whether the picker chose it or it came from the fallback
// rotation.
func RecordTrack(st *config.Station, trackID, title, artist string, source *string, why string) {
	if source == nil {
		reason, err := ledger.ReasonForE(st, trackID, title)
		if err != nil {
			reportErr(err)
		}
		why = reason
		if why != "" {
			s := ledger.SourcePicker
			source = &s
		} else {
			s := ledger.SourceRotation
			source = &s
		}
	}
	if err := queue.Record(st, trackID, title, artist, *source, why); err != nil {
		reportErr(err)
		return
	}
	if err := directive.AdvanceForAiring(st, trackID, title); err != nil {
		reportErr(err)
	}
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
	observedMu.Unlock()
	if !seen {
		recent, err := queue.RecentE(st, 1)
		if err != nil {
			reportErr(err)
			return
		}
		seed := ""
		if len(recent) > 0 {
			entry := recent[len(recent)-1]
			seed = keyFor(jsonval.String(entry["artist"]), jsonval.String(entry["title"]))
		}
		observedMu.Lock()
		if existing, ok := observed[st.ID]; ok {
			lastKey = existing
		} else {
			observed[st.ID] = seed
			lastKey = seed
		}
		observedMu.Unlock()
	}
	if lastKey == key {
		return
	}
	if err := recordResolved(st, raw); err != nil {
		reportErr(err)
		return
	}
	observedMu.Lock()
	observed[st.ID] = key
	observedMu.Unlock()
}

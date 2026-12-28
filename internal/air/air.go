// Package air is the one path a pick takes from the picker onto the station: the
// mixer queue slot, the fallback rotation, the pick log and the station's
// last-airing summary all move together here.
package air

import (
	"fmt"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/presence"
	"github.com/rxavier/spica/internal/queue"
)

// Aired is the result of one attempt to put a pick on air.
type Aired struct {
	OK        bool
	Position  int
	Displaced string
	Why       string
}

// Pick is the minimum a pick needs to air: the track, its reason, and the detail
// recorded in the pick ledger.
type Pick struct {
	Track  *model.Track
	Reason string
	Detail map[string]any
}

// LastState is the per-station last-airing summary, guarded for concurrent reads
// from the API and writes from the pick loop.
type LastState struct {
	mu sync.RWMutex
	m  map[string]map[string]any
}

// NewLastState returns an empty last-airing store.
func NewLastState() *LastState {
	return &LastState{m: make(map[string]map[string]any)}
}

// Get returns a copy of a station's summary, or an empty map.
func (l *LastState) Get(stationID string) map[string]any {
	l.mu.RLock()
	defer l.mu.RUnlock()
	entry := l.m[stationID]
	if entry == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(entry))
	for k, v := range entry {
		out[k] = v
	}
	return out
}

// Set replaces a station's summary.
func (l *LastState) Set(stationID string, entry map[string]any) {
	copied := make(map[string]any, len(entry))
	for k, v := range entry {
		copied[k] = v
	}
	l.mu.Lock()
	l.m[stationID] = copied
	l.mu.Unlock()
}

// Update merges fields into a station's summary.
func (l *LastState) Update(stationID string, fields map[string]any) {
	l.mu.Lock()
	entry := l.m[stationID]
	if entry == nil {
		entry = make(map[string]any)
		l.m[stationID] = entry
	}
	for k, v := range fields {
		entry[k] = v
	}
	l.mu.Unlock()
}

// Clear forgets every station's summary.
func (l *LastState) Clear() {
	l.mu.Lock()
	l.m = make(map[string]map[string]any)
	l.mu.Unlock()
}

// Last is the package-wide last-airing summary.
var Last = NewLastState()

// LastGet returns a copy of a station's last-airing summary.
func LastGet(stationID string) map[string]any { return Last.Get(stationID) }

// LastUpdate merges fields into a station's last-airing summary.
func LastUpdate(stationID string, fields map[string]any) { Last.Update(stationID, fields) }

// LastSet replaces a station's last-airing summary.
func LastSet(stationID string, entry map[string]any) { Last.Set(stationID, entry) }

// LastClear forgets every station's summary.
func LastClear() { Last.Clear() }

// AirPick puts pick on st, records it, and updates the station's last summary.
func AirPick(st *config.Station, pick Pick, displace bool, logs ...func(string)) Aired {
	logf := func(s string) { fmt.Println(s) }
	if len(logs) > 0 && logs[0] != nil {
		logf = logs[0]
	}
	if pick.Track == nil {
		return Aired{OK: false, Why: "pick has no track"}
	}
	track := pick.Track
	uri := cues.ForQueueURI(st, track.ID, track.URI)
	line := track.AsLine()
	displaced := ""

	if displace {
		var err error
		displaced, err = queue.Replace(st, uri, line)
		if err != nil {
			return Aired{OK: false, Why: err.Error()}
		}
		if displaced != "" {
			pool.RewindTo(st, displaced, logf)
		} else if err := pool.SkipPast([]*config.Station{st}, track.ID, logf); err != nil {
			logf(err.Error())
		}
	} else {
		pushed, err := queue.Push(st, uri, line)
		if err != nil {
			return Aired{OK: false, Why: err.Error()}
		}
		if !pushed {
			return Aired{OK: false, Why: "one already waiting — pick dropped"}
		}
		if err := pool.SkipPast([]*config.Station{st}, track.ID, logf); err != nil {
			logf(err.Error())
		}
	}

	states := icecast.ListenStates()
	listeners := icecast.TotalListeners(states, st)
	if err := queue.RecordPick(st, track.ID, track.Title, track.Artist, pick.Reason,
		presence.Reason(st.ID, listeners), pick.Detail); err != nil {
		// The queue/pool already moved; the track will air, but the pick ledger
		// missed this record. Report it without claiming the pick was dropped.
		logf("pick ledger: " + err.Error())
	}
	now := time.Now()
	Last.Set(st.ID, map[string]any{
		"listeners": listeners,
		"pushed":    float64(now.UnixNano()) / 1e9,
		"queued":    line,
		"why":       pick.Reason,
		"at":        now.UTC().Format("15:04:05"),
	})
	return Aired{OK: true, Position: 0, Displaced: displaced}
}

// AirRotation queues a guard-selected fallback rotation track. It moves the
// pool and last summary like a pick but deliberately writes no pick-ledger
// entry, so history records the airing as fallback_rotation.
func AirRotation(st *config.Station, track *model.Track, logs ...func(string)) Aired {
	logf := func(s string) { fmt.Println(s) }
	if len(logs) > 0 && logs[0] != nil {
		logf = logs[0]
	}
	if track == nil {
		return Aired{OK: false, Why: "rotation has no track"}
	}
	uri := cues.ForQueueURI(st, track.ID, track.URI)
	line := track.AsLine()
	pushed, err := queue.Push(st, uri, line)
	if err != nil {
		return Aired{OK: false, Why: err.Error()}
	}
	if !pushed {
		return Aired{OK: false, Why: "one already waiting — rotation dropped"}
	}
	if err := pool.SkipPast([]*config.Station{st}, track.ID, logf); err != nil {
		logf(err.Error())
	}
	states := icecast.ListenStates()
	listeners := icecast.TotalListeners(states, st)
	now := time.Now()
	Last.Set(st.ID, map[string]any{
		"listeners": listeners,
		"pushed":    float64(now.UnixNano()) / 1e9,
		"queued":    line,
		"why":       "Rotation",
		"at":        now.UTC().Format("15:04:05"),
	})
	return Aired{OK: true, Position: 0}
}

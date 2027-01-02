// Package synthetic owns the off-air station clock.
package synthetic

import (
	"fmt"
	"log"
	"math/rand"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/store"
)

const (
	FailBackoffS      = 30.0
	FallbackDurationS = 180
)

// Logf is the package logger (replaceable in tests).
var Logf = func(format string, args ...any) { log.Printf(format, args...) }

// TrackState is the synthetic clock's current track and timeline position.
type TrackState struct {
	TrackID     string
	URI         string
	Line        string
	Artist      string
	Title       string
	Source      string
	Why         string
	YearEscape  bool
	StyleEscape bool
	StartedAt   float64
	Duration    int
	RetryAt     float64
	Recorded    bool
}

var (
	stateMu sync.RWMutex
	states  = map[string]*TrackState{}
	nowFn   = time.Now
)

func Reset() {
	stateMu.Lock()
	states = map[string]*TrackState{}
	stateMu.Unlock()
}

func now() float64 { return float64(nowFn().UnixNano()) / 1e9 }

func loadState(stationID string) (TrackState, bool) {
	stateMu.RLock()
	defer stateMu.RUnlock()
	e, ok := states[stationID]
	if !ok || e == nil {
		return TrackState{}, false
	}
	return *e, true
}

func storeState(stationID string, e TrackState) {
	stateMu.Lock()
	copyEntry := e
	states[stationID] = &copyEntry
	stateMu.Unlock()
}

// Active reports whether a synthetic clock exists for the station.
func Active(st *config.Station) bool {
	_, ok := loadState(st.ID)
	return ok
}

// Current returns the synthetic clock's current track state.
func Current(st *config.Station) (TrackState, bool) {
	return loadState(st.ID)
}

// Clear removes the station's synthetic clock.
func Clear(st *config.Station) {
	stateMu.Lock()
	delete(states, st.ID)
	stateMu.Unlock()
}

func trackFromRow(row *model.Track, lib *picker.Library) *model.Track {
	if row == nil {
		return nil
	}
	return lib.Full(row)
}

func rowForID(id string) *model.Track {
	conn, err := state.Conn()
	if err != nil {
		Logf("[synthetic] load track %s: %v", id, err)
		return nil
	}
	row, err := store.TrackByID(conn, id)
	if err != nil {
		Logf("[synthetic] load track %s: %v", id, err)
		return nil
	}
	return row
}

func historyNeed(lib *picker.Library, st *config.Station) int {
	need := picker.ReadPicks
	shape, err := lib.ShapeOf(st)
	if err != nil {
		return need
	}
	for _, n := range []int{shape.TrackWindow, shape.ArtistWindow, shape.TrackRepeatWindow} {
		if n > need {
			need = n
		}
	}
	return need
}

func guardHistory(st *config.Station, lib *picker.Library) ([]map[string]any, error) {
	need := historyNeed(lib, st)
	rows, err := queue.RecentOffAirE(st, need)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	if e, ok := loadState(st.ID); ok && e.TrackID != "" && !e.Recorded {
		rows = append(rows, map[string]any{
			"t":            ledger.UTCStamp(e.StartedAt),
			"id":           e.TrackID,
			"title":        e.Title,
			"artist":       e.Artist,
			"source":       e.Source,
			"why":          e.Why,
			"year_escape":  e.YearEscape,
			"style_escape": e.StyleEscape,
			"offair":       true,
		})
	}
	return rows, nil
}

func pickFromPool(st *config.Station, lib *picker.Library, history []map[string]any) (*picker.Pick, error) {
	ids, err := pool.RotationIDs(st)
	if err != nil {
		Logf("[%s] select fallback rotation: %v", st.ID, err)
		return nil, fmt.Errorf("synthetic fallback rotation: %w", err)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := lib.TracksInOrder(ids)
	if err != nil {
		return nil, fmt.Errorf("synthetic fallback rotation: %w", err)
	}
	shape, err := lib.ShapeOf(st)
	if err != nil {
		return nil, err
	}
	track, err := picker.RotationTrack(lib, st, shape, rows, picker.Recent{
		Plays:  history,
		Queued: []string{},
	})
	if err != nil {
		return nil, fmt.Errorf("synthetic fallback rotation: %w", err)
	}
	if track == nil {
		return nil, nil
	}
	return &picker.Pick{Track: track, Reason: "Rotation", Strategy: "random"}, nil
}

func choose(st *config.Station, lib *picker.Library, history []map[string]any) (*picker.Pick, error) {
	if st.AlwaysPickVal {
		rng := rand.New(rand.NewSource(nowFn().UnixNano()))
		p, err := picker.PickNextWithOptions(lib, st, rng, history, []string{}, true, nil, nil)
		if err != nil {
			Logf("[%s] synthetic picker: %v", st.ID, err)
		} else if p != nil {
			return p, nil
		}
	}
	return pickFromPool(st, lib, history)
}

func noteAdvanceFailure(st *config.Station) {
	e, ok := loadState(st.ID)
	if !ok {
		return
	}
	e.RetryAt = now() + FailBackoffS
	storeState(st.ID, e)
}

func advance(st *config.Station, lib *picker.Library, start *float64) (*picker.Pick, error) {
	history, err := guardHistory(st, lib)
	if err != nil {
		noteAdvanceFailure(st)
		return nil, fmt.Errorf("synthetic history: %w", err)
	}
	chosen, err := choose(st, lib, history)
	if err != nil {
		noteAdvanceFailure(st)
		return nil, err
	}
	picked, err := advanceWithChoice(st, lib, start, chosen)
	if err != nil {
		noteAdvanceFailure(st)
		return nil, err
	}
	return picked, nil
}

func advanceWithChoice(st *config.Station, lib *picker.Library, start *float64,
	chosen *picker.Pick) (*picker.Pick, error) {
	startAt := now()
	if start != nil {
		startAt = *start
	}
	if chosen == nil {
		Logf("[%s] synthetic clock has nothing playable", st.ID)
		storeState(st.ID, TrackState{StartedAt: startAt, RetryAt: startAt + FailBackoffS})
		return nil, nil
	}
	track := chosen.Track
	picked := chosen.Reason != "Rotation" || chosen.Strategy != "random"
	source := ledger.SourcePicker
	why := chosen.Reason
	yearEscape := chosen.YearEscape
	styleEscape := chosen.StyleEscape
	if !picked {
		source = ledger.SourceRotation
		why = ""
		yearEscape = false
		styleEscape = false
	}
	if err := queue.RecordOffAir(st, track.ID, track.Title, track.Artist, source, why,
		yearEscape, styleEscape); err != nil {
		Logf("[%s] synthetic history write failed: %v", st.ID, err)
		return nil, fmt.Errorf("synthetic history write: %w", err)
	}
	if picked {
		if err := queue.RecordPickOffAir(st, track.ID, track.Title, track.Artist,
			chosen.Reason, chosen.Detail()); err != nil {
			Logf("[%s] synthetic record pick failed: %v", st.ID, err)
		}
	}
	duration := track.Duration
	if duration == 0 {
		duration = FallbackDurationS
	}
	duration = cues.OnAirDuration(st, track.ID, duration)
	storeState(st.ID, TrackState{
		TrackID:     track.ID,
		URI:         track.URI,
		Line:        track.Artist + " - " + track.Title,
		Artist:      track.Artist,
		Title:       track.Title,
		Source:      source,
		Why:         why,
		YearEscape:  yearEscape,
		StyleEscape: styleEscape,
		StartedAt:   startAt,
		Duration:    duration,
		Recorded:    true,
	})
	Logf("[%s] synthetic %s — %s", st.ID, track.Artist, track.Title)
	return chosen, nil
}

// EnterLocked refreshes the synthetic clock from the newest history row, or
// advances to the next track when that row has expired. It reports false when
// the library handle cannot be opened and no clock state was installed.
func EnterLocked(st *config.Station) bool {
	lib, err := state.Library()
	if err != nil {
		Logf("[%s] synthetic enter: %v", st.ID, err)
		return false
	}
	at := now()
	if recent, err := queue.RecentE(st, 1); err == nil && len(recent) > 0 {
		entry := recent[len(recent)-1]
		id := jsonval.MapString(entry, "id")
		started := ledger.ParseStamp(jsonval.MapString(entry, "t"))
		if id != "" && started != nil {
			row := rowForID(id)
			track := trackFromRow(row, lib)
			if track != nil {
				rawDuration := row.Duration
				if rawDuration == 0 {
					rawDuration = track.Duration
				}
				if rawDuration == 0 {
					rawDuration = FallbackDurationS
				}
				duration := cues.OnAirDuration(st, track.ID, rawDuration)
				if at < *started+float64(duration) {
					storeState(st.ID, TrackState{
						TrackID:     track.ID,
						URI:         track.URI,
						Line:        track.Artist + " - " + track.Title,
						Artist:      track.Artist,
						Title:       track.Title,
						Source:      jsonval.MapString(entry, "source"),
						Why:         jsonval.MapString(entry, "why"),
						YearEscape:  jsonval.Truthy(entry["year_escape"]),
						StyleEscape: jsonval.Truthy(entry["style_escape"]),
						StartedAt:   *started,
						Duration:    duration,
						Recorded:    jsonval.Truthy(entry["offair"]),
					})
					return true
				}
			}
		}
	}
	storeState(st.ID, TrackState{})
	if _, err := advance(st, lib, &at); err != nil {
		Logf("[%s] synthetic advance: %v", st.ID, err)
	}
	return true
}

// EnsureCurrentLocked returns a valid current synthetic track, advancing if the
// clock is empty or expired. It respects the advance backoff.
func EnsureCurrentLocked(st *config.Station, at float64) (TrackState, bool) {
	e, ok := loadState(st.ID)
	if !ok || !(e.TrackID != "" && e.URI != "" && e.Duration > 0) ||
		at >= e.StartedAt+float64(e.Duration) {
		if ok && e.RetryAt > at {
			return TrackState{}, false
		}
		lib, err := state.Library()
		if err != nil {
			Logf("[%s] synthetic library: %v", st.ID, err)
			return TrackState{}, false
		}
		if _, err := advance(st, lib, &at); err != nil {
			Logf("[%s] synthetic advance: %v", st.ID, err)
			return TrackState{}, false
		}
		e, ok = loadState(st.ID)
		if !ok || !(e.TrackID != "" && e.URI != "" && e.Duration > 0) {
			Logf("[%s] go_live without a synthetic track", st.ID)
			return TrackState{}, false
		}
	}
	return e, true
}

// TickAll advances every active synthetic station whose current track has run out.
func TickAll() {
	stations, err := state.Stations()
	if err != nil {
		Logf("[synthetic] load stations: %v", err)
		return
	}
	for _, st := range stations {
		func() {
			defer func() {
				if r := recover(); r != nil {
					Logf("[%s] synthetic tick failed: %v", st.ID, r)
				}
			}()
			unlock := state.LockStation(st.ID)
			defer unlock()
			e, ok := loadState(st.ID)
			if !ok {
				return
			}
			at := now()
			if e.RetryAt > at {
				return
			}
			if e.Duration <= 0 {
				lib, err := state.Library()
				if err != nil {
					Logf("[%s] synthetic library: %v", st.ID, err)
				} else if _, err := advance(st, lib, &at); err != nil {
					Logf("[%s] synthetic advance: %v", st.ID, err)
				}
				return
			}
			end := e.StartedAt + float64(e.Duration)
			if at < end {
				return
			}
			lib, err := state.Library()
			if err != nil {
				Logf("[%s] synthetic library: %v", st.ID, err)
				return
			}
			start := at
			if at-end <= 5 {
				start = end
			}
			if _, err := advance(st, lib, &start); err != nil {
				Logf("[%s] synthetic advance: %v", st.ID, err)
			}
		}()
	}
}

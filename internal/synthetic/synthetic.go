// Package synthetic owns the off-air station clock.
package synthetic

import (
	"fmt"
	"log"
	"math/rand"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/ledger"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/model"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/plays"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/presence"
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

type stateEntry struct {
	Mode      string
	TrackID   string
	URI       string
	Line      string
	StartedAt float64
	Duration  int
	RetryAt   float64
	LiveAt    float64
}

var (
	stateMu sync.RWMutex
	states  = map[string]*stateEntry{}
	nowFn   = time.Now

	wakeCh = make(chan struct{}, 1)
)

// Wake returns a channel signaled when a station goes live and the picker loop
// should run immediately instead of waiting for its next poll tick.
func Wake() <-chan struct{} { return wakeCh }

func signalWake() {
	select {
	case wakeCh <- struct{}{}:
	default:
	}
}

func Reset() {
	stateMu.Lock()
	states = map[string]*stateEntry{}
	stateMu.Unlock()
	select {
	case <-wakeCh:
	default:
	}
}

func loadState(stationID string) (stateEntry, bool) {
	stateMu.RLock()
	defer stateMu.RUnlock()
	e, ok := states[stationID]
	if !ok || e == nil {
		return stateEntry{}, false
	}
	return *e, true
}

func storeState(stationID string, e stateEntry) {
	stateMu.Lock()
	copyEntry := e
	states[stationID] = &copyEntry
	stateMu.Unlock()
}

func entryFor(st *config.Station) stateEntry {
	e, ok := loadState(st.ID)
	if !ok {
		return stateEntry{Mode: "live"}
	}
	return e
}

// ensureLiveState marks a station live if it has no recorded clock yet.
func ensureLiveState(stationID string) {
	stateMu.Lock()
	if states[stationID] == nil {
		states[stationID] = &stateEntry{Mode: "live"}
	}
	stateMu.Unlock()
}

func now() float64 { return float64(nowFn().UnixNano()) / 1e9 }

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

func currentFromLedger(st *config.Station, lib *picker.Library, at float64) (*model.Track, float64, int) {
	played := queue.Recent(st, 1)
	if len(played) == 0 {
		return nil, 0, 0
	}
	entry := played[len(played)-1]
	trackID := jsonval.MapString(entry, "id")
	startedPtr := ledger.ParseStamp(jsonval.MapString(entry, "t"))
	if trackID == "" || startedPtr == nil {
		return nil, 0, 0
	}
	row := rowForID(trackID)
	track := trackFromRow(row, lib)
	if track == nil {
		return nil, 0, 0
	}
	duration := 0
	if row != nil {
		duration = row.Duration
	}
	if duration == 0 && track.Duration != 0 {
		duration = track.Duration
	}
	if duration == 0 {
		duration = FallbackDurationS
	}
	duration = cues.OnAirDuration(st, track.ID, duration)
	if at >= *startedPtr+float64(duration) {
		return nil, 0, 0
	}
	return track, *startedPtr, duration
}

func currentFromNow(st *config.Station, lib *picker.Library, at float64) (*model.Track, float64, int) {
	raw := mixer.NowTail(st)
	if raw == "" {
		return nil, 0, 0
	}
	id, artist, title := queue.SplitNowLine(raw)
	var hit *model.Track
	var err error
	if id != "" {
		hit, err = state.FindTrackByID(id)
	} else {
		hit, err = state.FindTrack(artist, title)
	}
	if err != nil || hit == nil {
		return nil, 0, 0
	}
	row := rowForID(hit.ID)
	if row == nil {
		return nil, 0, 0
	}
	info, err := os.Stat(st.NowFile())
	if err != nil {
		return nil, 0, 0
	}
	track := trackFromRow(row, lib)
	if track == nil {
		return nil, 0, 0
	}
	duration := row.Duration
	if duration == 0 {
		duration = track.Duration
	}
	if duration == 0 {
		duration = FallbackDurationS
	}
	duration = cues.OnAirDuration(st, track.ID, duration)
	started := float64(info.ModTime().UnixNano()) / 1e9
	if at >= started+float64(duration) {
		return nil, 0, 0
	}
	return track, started, duration
}

func pickFromPool(st *config.Station, lib *picker.Library) (*picker.Pick, error) {
	track, err := pool.SelectRotation(st, lib)
	if err != nil {
		Logf("[%s] select fallback rotation: %v", st.ID, err)
		return nil, fmt.Errorf("synthetic fallback rotation: %w", err)
	}
	if track == nil {
		return nil, nil
	}
	return &picker.Pick{Track: track, Reason: "Rotation", Strategy: "random"}, nil
}

func splitLines(s string) []string {
	lines := strings.Split(strings.ReplaceAll(s, "\r", ""), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

func choose(st *config.Station, lib *picker.Library) (*picker.Pick, error) {
	if st.AlwaysPickVal {
		rng := rand.New(rand.NewSource(nowFn().UnixNano()))
		p, err := picker.PickNextWithOptions(lib, st, rng, nil, []string{}, true, nil, nil)
		if err != nil {
			Logf("[%s] synthetic picker: %v", st.ID, err)
		} else if p != nil {
			return p, nil
		}
	}
	return pickFromPool(st, lib)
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
	chosen, err := choose(st, lib)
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
	e := entryFor(st)
	if chosen == nil {
		Logf("[%s] synthetic clock has nothing playable", st.ID)
		e.Duration = 0
		e.StartedAt = startAt
		e.RetryAt = startAt + FailBackoffS
		e.TrackID, e.URI, e.Line = "", "", ""
		storeState(st.ID, e)
		return nil, nil
	}
	track := chosen.Track
	picked := chosen.Reason != "Rotation" || chosen.Strategy != "random"
	line := track.Artist + " - " + track.Title
	pending, err := mixer.WriteNow(st, queue.NowLine(track.ID, track.Artist, track.Title))
	if err != nil {
		Logf("[%s] synthetic now write failed: %v", st.ID, err)
		return nil, fmt.Errorf("synthetic now write: %w", err)
	}
	if picked {
		if err := queue.RecordPick(st, track.ID, track.Title, track.Artist, chosen.Reason,
			presence.Reason(st.ID, 0), chosen.Detail()); err != nil {
			Logf("[%s] synthetic record pick failed: %v", st.ID, err)
		}
	}
	if err := pool.SkipPast([]*config.Station{st}, track.ID, func(s string) { Logf("%s", s) }); err != nil {
		Logf("%v", err)
	}
	for _, old := range pending {
		plays.Record(st, old)
	}
	if picked {
		plays.RecordTrack(st, track.ID, track.Title, track.Artist, nil, "")
	} else {
		src := ledger.SourceRotation
		plays.RecordTrack(st, track.ID, track.Title, track.Artist, &src, "")
	}
	if _, err := os.Stat(st.NowFile()); err != nil {
		Logf("[%s] synthetic now stat: %v", st.ID, err)
	} else {
		t := time.Unix(int64(startAt), int64((startAt-float64(int64(startAt)))*1e9))
		if err := os.Chtimes(st.NowFile(), t, t); err != nil {
			Logf("[%s] synthetic now mtime: %v", st.ID, err)
		}
	}
	duration := track.Duration
	if duration == 0 {
		duration = FallbackDurationS
	}
	duration = cues.OnAirDuration(st, track.ID, duration)
	e.Mode = "synth"
	e.TrackID = track.ID
	e.URI = track.URI
	e.Line = line
	e.StartedAt = startAt
	e.Duration = duration
	e.RetryAt = 0
	storeState(st.ID, e)
	Logf("[%s] synthetic %s — %s", st.ID, track.Artist, track.Title)
	return chosen, nil
}

// Enter takes over a station that has just gone off air.
func Enter(st *config.Station) {
	unlock := state.LockStation(st.ID)
	defer unlock()
	if err := directive.Clear(st); err != nil {
		Logf("[%s] synthetic enter clear directive: %v", st.ID, err)
	}
	e := entryFor(st)
	if e.Mode == "synth" {
		return
	}
	lib, err := state.Library()
	if err != nil {
		Logf("[%s] synthetic enter: %v", st.ID, err)
		return
	}
	at := now()
	if err := queue.Clear(st); err != nil {
		Logf("[%s] synthetic enter clear queue: %v", st.ID, err)
	}
	if !mixer.ClearWaiting(st) {
		Logf("[%s] synthetic enter clear waiting: mixer unavailable", st.ID)
	}
	track, started, duration := currentFromNow(st, lib, at)
	if track == nil {
		track, started, duration = currentFromLedger(st, lib, at)
	}
	e.Mode = "synth"
	e.LiveAt = 0
	if track != nil {
		e.TrackID = track.ID
		e.URI = track.URI
		e.Line = track.Artist + " - " + track.Title
		e.StartedAt = started
		e.Duration = duration
		e.RetryAt = 0
		storeState(st.ID, e)
		return
	}
	e.TrackID, e.URI, e.Line, e.Duration, e.RetryAt = "", "", "", 0, 0
	storeState(st.ID, e)
	if _, err := advance(st, lib, &at); err != nil {
		Logf("[%s] synthetic advance: %v", st.ID, err)
	}
}

func IsSynthetic(st *config.Station) bool {
	e, ok := loadState(st.ID)
	return ok && e.Mode == "synth"
}

func RecentlyLive(st *config.Station, seconds float64) bool {
	if seconds == 0 {
		seconds = 5.0
	}
	e, ok := loadState(st.ID)
	if !ok || e.Mode != "live" || e.LiveAt == 0 {
		return false
	}
	return now()-e.LiveAt < seconds
}

// Startup initialises every station once the app has its first Icecast snapshot.
func Startup(stations []*config.Station, snap map[string]icecast.MountState, confirmed bool) {
	if snap == nil {
		snap = icecast.ListenStates()
	}
	for _, st := range stations {
		func() {
			defer func() {
				if r := recover(); r != nil {
					Logf("[%s] synthetic startup failed: %v", st.ID, r)
					ensureLiveState(st.ID)
				}
			}()
			if !confirmed {
				ensureLiveState(st.ID)
				return
			}
			if _, _, live := icecast.LiveMount(snap, st); live {
				ensureLiveState(st.ID)
			} else {
				Enter(st)
			}
		}()
	}
}

// TickAll advances every synthetic station whose current track has run out.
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
			if !ok || e.Mode != "synth" {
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

func removeHandoffMarker(st *config.Station) error {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		err := os.Remove(st.HandoffFile())
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		last = err
		time.Sleep(20 * time.Millisecond)
	}
	return last
}

func discardHandoff(st *config.Station) {
	if !mixer.StopStage(st) {
		Logf("[%s] handoff cleanup: stop stage failed", st.ID)
	}
	if err := removeHandoffMarker(st); err != nil {
		Logf("[%s] handoff cleanup: remove marker: %v", st.ID, err)
	}
	if err := queue.Clear(st); err != nil {
		Logf("[%s] handoff cleanup: clear queue: %v", st.ID, err)
	}
	if !mixer.ClearWaiting(st) {
		Logf("[%s] handoff cleanup: clear waiting failed", st.ID)
	}
}

func waitLiveLine(st *config.Station, trackID, line string, timeout float64) bool {
	if timeout == 0 {
		timeout = 2.0
	}
	_, wantArtist, wantTitle := queue.SplitNowLine(line)
	deadline := time.Now().Add(time.Duration(timeout * float64(time.Second)))
	for time.Now().Before(deadline) {
		id, artist, title := queue.SplitNowLine(mixer.LiveLine(st))
		if trackID != "" {
			if id == trackID && artist == wantArtist && title == wantTitle {
				return true
			}
		} else if artist == wantArtist && title == wantTitle {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// GoLive starts a listener stream at the synthetic current track's position.
func GoLive(st *config.Station, codec string) bool {
	unlock := state.LockStation(st.ID)
	defer unlock()
	e := entryFor(st)
	if e.Mode != "synth" {
		started := mixer.Start(st, codec)
		if started {
			if err := plays.SyncNow(st); err != nil {
				Logf("[%s] record now before boundary: %v", st.ID, err)
			}
			onAirID, _, _ := queue.SplitNowLine(mixer.NowTail(st))
			if err := queue.MarkBoundary(st, onAirID); err != nil {
				Logf("[%s] boundary track: %v", st.ID, err)
			}
			e.Mode = "live"
			e.LiveAt = now()
			storeState(st.ID, e)
			signalWake()
		}
		return started
	}
	lib, err := state.Library()
	if err != nil {
		return false
	}
	at := now()
	if !(e.TrackID != "" && e.URI != "" && e.Duration > 0) ||
		at >= e.StartedAt+float64(e.Duration) {
		if e.RetryAt > at {
			return false
		}
		if _, err := advance(st, lib, &at); err != nil {
			Logf("[%s] synthetic advance: %v", st.ID, err)
			return false
		}
		e = entryFor(st)
	}
	if !(e.TrackID != "" && e.URI != "" && e.Duration > 0) {
		Logf("[%s] go_live without a synthetic track", st.ID)
		return false
	}
	elapsed := int(at - e.StartedAt)
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed > e.Duration-1 {
		elapsed = e.Duration - 1
		if elapsed < 0 {
			elapsed = 0
		}
	}
	uri := cues.ForHandoffURI(st, e.TrackID, e.URI, float64(elapsed))
	if err := atomic.Write(st.HandoffFile(), e.Line+"\n", nil); err != nil {
		Logf("[%s] synthetic handoff marker: %v", st.ID, err)
		return false
	}
	completed := false
	encoderStarted := false
	defer func() {
		if completed {
			return
		}
		if encoderStarted && !mixer.Stop(st, codec) {
			Logf("[%s] handoff cleanup: stop encoder failed", st.ID)
		}
		discardHandoff(st)
	}()

	hadQueued := queue.Queued(st) != ""
	if err := queue.Clear(st); err != nil {
		Logf("[%s] synthetic handoff clear queue: %v", st.ID, err)
		return false
	}
	waitingBefore := mixer.PendingRIDs(st)
	if !mixer.ClearWaiting(st) {
		Logf("[%s] synthetic handoff clear waiting: mixer unavailable", st.ID)
		return false
	}
	if hadQueued || len(waitingBefore) > 0 {
		time.Sleep(300 * time.Millisecond)
		if !mixer.ClearWaiting(st) {
			Logf("[%s] synthetic handoff second clear waiting failed", st.ID)
		}
	}
	if !mixer.FlushAndSkip(st) {
		Logf("[%s] synthetic handoff could not clear the stale source", st.ID)
		return false
	}
	before := mixer.AllRIDs()
	if _, err := queue.Replace(st, uri, e.Line); err != nil {
		Logf("[%s] synthetic handoff could not queue: %v", st.ID, err)
		return false
	}
	if _, ok := mixer.WaitNewRequest(before, uri); !ok {
		Logf("[%s] synthetic handoff request was not ready", st.ID)
		return false
	}
	if !mixer.StartStage(st) {
		Logf("[%s] synthetic handoff could not start staging", st.ID)
		return false
	}
	if !waitLiveLine(st, e.TrackID, e.Line, 2.0) {
		Logf("[%s] synthetic handoff did not switch the source", st.ID)
		return false
	}
	if !mixer.StopStage(st) {
		Logf("[%s] synthetic handoff could not stop staging", st.ID)
		return false
	}
	if !mixer.Start(st, codec) {
		Logf("[%s] synthetic handoff could not start the encoder", st.ID)
		mixer.Stop(st, codec)
		return false
	}
	encoderStarted = true
	time.Sleep(100 * time.Millisecond)
	if err := removeHandoffMarker(st); err != nil {
		Logf("[%s] synthetic handoff could not remove marker: %v", st.ID, err)
		return false
	}
	if err := plays.SyncNow(st); err != nil {
		Logf("[%s] record now before boundary: %v", st.ID, err)
	}
	if err := queue.MarkBoundary(st, e.TrackID); err != nil {
		Logf("[%s] boundary track: %v", st.ID, err)
	}
	e.Mode = "live"
	e.LiveAt = now()
	e.RetryAt = 0
	storeState(st.ID, e)
	signalWake()
	completed = true
	Logf("[%s] live at %ds of %s", st.ID, elapsed, e.Line)
	return true
}

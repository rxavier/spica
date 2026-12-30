// Package synthetic owns the off-air station clock.
package synthetic

import (
	"errors"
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

func choose(st *config.Station, lib *picker.Library, dir *directive.State, skipID string) (*picker.Pick, error) {
	dirActive := dir != nil && dir.Active()
	if st.AlwaysPickVal || dirActive {
		rng := rand.New(rand.NewSource(nowFn().UnixNano()))
		var opts *picker.PickOptions
		if dir != nil || skipID != "" {
			opts = &picker.PickOptions{Directive: dir}
			if skipID != "" {
				opts.ExcludeIDs = map[string]bool{skipID: true}
				opts.SkipIDs = opts.ExcludeIDs
			}
		}
		p, err := picker.PickNextWithOptions(lib, st, rng, nil, []string{}, true, nil, opts)
		if err != nil {
			Logf("[%s] synthetic picker: %v", st.ID, err)
			if dirActive || skipID != "" {
				return nil, err
			}
		} else if p != nil {
			return p, nil
		}
	}
	return pickFromPool(st, lib)
}

func advance(st *config.Station, lib *picker.Library, start *float64) (*picker.Pick, error) {
	dir, err := directive.Load(st)
	if err != nil {
		Logf("[%s] load directive: %v", st.ID, err)
	}
	chosen, err := choose(st, lib, dir, "")
	if err != nil {
		return nil, err
	}
	return advanceWithChoice(st, lib, start, chosen, dir)
}

func advanceWithChoice(st *config.Station, lib *picker.Library, start *float64,
	chosen *picker.Pick, dir *directive.State) (*picker.Pick, error) {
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
	if chosen.DirectiveUnusable && dir != nil {
		if err := directive.Clear(st); err != nil {
			Logf("[%s] clear unusable directive: %v", st.ID, err)
		}
	} else if picked && dir != nil && chosen.DirectiveApplied {
		if err := directive.Advance(st, dir.Generation, track.ID, chosen.ResetStyleAnchor); err != nil {
			Logf("[%s] advance directive: %v", st.ID, err)
		}
	}
	Logf("[%s] synthetic %s — %s", st.ID, track.Artist, track.Title)
	return chosen, nil
}

// CurrentTrackID returns the track the synthetic clock is currently holding.
func CurrentTrackID(st *config.Station) string {
	e := entryFor(st)
	if e.Mode != "synth" {
		return ""
	}
	return e.TrackID
}

// ErrNotSynthetic reports a control aimed at a live station.
var ErrNotSynthetic = errors.New("station is not synthetic")

// ErrNothingPlayable reports an empty station.
var ErrNothingPlayable = errors.New("nothing playable")

// ErrDirectiveUnavailable reports that no candidate matched an active directive.
var ErrDirectiveUnavailable = errors.New("could not pick a track in the requested direction")

// SkipNowLocked cuts the synthetic current track and advances straight to the
// next picker choice, without the skipped track. The caller must hold
// state.LockStation.
func SkipNowLocked(st *config.Station) (*picker.Pick, error) {
	e := entryFor(st)
	if e.Mode != "synth" {
		return nil, ErrNotSynthetic
	}
	if err := plays.SyncNow(st); err != nil {
		Logf("[%s] synthetic sync now: %v", st.ID, err)
		return nil, err
	}
	dir, err := directive.Load(st)
	if err != nil {
		return nil, err
	}
	skipped := e.TrackID
	previous := ""
	var pickDir *directive.State
	if dir != nil {
		copied := *dir
		if skipped != "" {
			previous, err = queue.LatestUnskippedID(st, skipped)
			if err != nil {
				return nil, err
			}
			copied.OnSkip(skipped, previous)
		}
		if copied.Active() {
			pickDir = &copied
		}
	}
	lib, err := state.Library()
	if err != nil {
		return nil, err
	}
	chosen, err := choose(st, lib, pickDir, skipped)
	if err != nil {
		return nil, err
	}
	if chosen == nil {
		return nil, ErrNothingPlayable
	}
	committed := dir
	if committed != nil && skipped != "" {
		committed, err = directive.ReanchorOnSkip(st, skipped, previous, dir.Generation)
		if err != nil {
			return nil, err
		}
	}
	advanceDir := directive.AdvanceTarget(dir, pickDir, committed, skipped, previous)
	if chosen.DirectiveApplied && advanceDir != nil {
		chosen.DirectiveGeneration = advanceDir.Generation
	} else if !chosen.DirectiveApplied {
		chosen.DirectiveGeneration = 0
	}
	at := now()
	if _, err := advanceWithChoice(st, lib, &at, chosen, advanceDir); err != nil {
		if rerr := directive.Restore(st, dir); rerr != nil {
			Logf("[%s] restore directive: %v", st.ID, rerr)
		}
		return nil, err
	}
	if skipped != "" {
		if err := queue.MarkSkippedBefore(st, skipped, chosen.Track.ID); err != nil {
			Logf("[%s] synthetic mark skipped %s: %v", st.ID, skipped, err)
		}
	}
	if chosen.DirectiveUnusable && dir != nil {
		if err := directive.Clear(st); err != nil {
			Logf("[%s] clear unusable directive: %v", st.ID, err)
		}
	}
	return chosen, nil
}

// ApplyDirectiveSkipLocked saves next for the current synthetic track, skips to
// its first qualifying pick and advances the directive. The caller must hold
// state.LockStation. Nothing is persisted unless a directive pick was found.
func ApplyDirectiveSkipLocked(st *config.Station, next directive.State) (*picker.Pick, error) {
	e := entryFor(st)
	if e.Mode != "synth" {
		return nil, ErrNotSynthetic
	}
	if err := plays.SyncNow(st); err != nil {
		Logf("[%s] synthetic sync now: %v", st.ID, err)
		return nil, err
	}
	skipped := e.TrackID
	previous, err := directive.Load(st)
	if err != nil {
		return nil, err
	}
	lib, err := state.Library()
	if err != nil {
		return nil, err
	}
	chosen, err := choose(st, lib, &next, skipped)
	if err != nil {
		return nil, err
	}
	if chosen == nil || !chosen.DirectiveApplied {
		return nil, ErrDirectiveUnavailable
	}
	saved, err := directive.Save(st, next)
	if err != nil {
		return nil, err
	}
	chosen.DirectiveGeneration = saved.Generation
	at := now()
	if _, err := advanceWithChoice(st, lib, &at, chosen, &saved); err != nil {
		if rerr := directive.Restore(st, previous); rerr != nil {
			Logf("[%s] restore directive: %v", st.ID, rerr)
		}
		return nil, err
	}
	if skipped != "" {
		if err := queue.MarkSkippedBefore(st, skipped, chosen.Track.ID); err != nil {
			Logf("[%s] synthetic mark skipped %s: %v", st.ID, skipped, err)
		}
	}
	return chosen, nil
}

// Enter takes over a station that has just gone off air.
func Enter(st *config.Station) {
	unlock := state.LockStation(st.ID)
	defer unlock()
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
			if e.Duration <= 0 {
				if at >= e.RetryAt {
					lib, err := state.Library()
					if err != nil {
						Logf("[%s] synthetic library: %v", st.ID, err)
					} else if _, err := advance(st, lib, &at); err != nil {
						Logf("[%s] synthetic advance: %v", st.ID, err)
					}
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
	if !(e.TrackID != "" && e.URI != "" && e.Duration > 0) {
		advance(st, lib, &at)
		e = entryFor(st)
	} else if at >= e.StartedAt+float64(e.Duration) {
		advance(st, lib, &at)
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

	hadQueued := queue.Queued(st) != ""
	if err := queue.Clear(st); err != nil {
		Logf("[%s] synthetic handoff clear queue: %v", st.ID, err)
		discardHandoff(st)
		return false
	}
	waitingBefore := mixer.PendingRIDs(st)
	if !mixer.ClearWaiting(st) {
		Logf("[%s] synthetic handoff clear waiting: mixer unavailable", st.ID)
		discardHandoff(st)
		return false
	}
	if hadQueued || len(waitingBefore) > 0 {
		time.Sleep(300 * time.Millisecond)
		if !mixer.ClearWaiting(st) {
			Logf("[%s] synthetic handoff second clear waiting failed", st.ID)
		}
	}
	before := mixer.AllRIDs()
	if _, err := queue.Replace(st, uri, e.Line); err != nil {
		Logf("[%s] synthetic handoff could not queue: %v", st.ID, err)
		discardHandoff(st)
		return false
	}
	rid, ok := mixer.WaitNewRequest(before, uri)
	if !ok {
		Logf("[%s] synthetic handoff request was not ready", st.ID)
		discardHandoff(st)
		return false
	}
	if !mixer.StartStage(st) {
		Logf("[%s] synthetic handoff could not start staging", st.ID)
		discardHandoff(st)
		return false
	}
	waiting := mixer.PendingRIDs(st)
	if waiting == nil {
		Logf("[%s] synthetic handoff could not read the waiting queue", st.ID)
		discardHandoff(st)
		return false
	}
	contains := false
	for _, w := range waiting {
		if w == fmt.Sprintf("%d", rid) {
			contains = true
		}
	}
	if contains {
		mixer.SkipStage(st)
	}
	if !waitLiveLine(st, e.TrackID, e.Line, 2.0) {
		Logf("[%s] synthetic handoff did not switch the source", st.ID)
		discardHandoff(st)
		return false
	}
	if !mixer.StopStage(st) {
		Logf("[%s] synthetic handoff could not stop staging", st.ID)
		discardHandoff(st)
		return false
	}
	if !mixer.Start(st, codec) {
		Logf("[%s] synthetic handoff could not start the encoder", st.ID)
		mixer.Stop(st, codec)
		discardHandoff(st)
		return false
	}
	time.Sleep(100 * time.Millisecond)
	if err := removeHandoffMarker(st); err != nil {
		Logf("[%s] synthetic handoff could not remove marker: %v", st.ID, err)
		discardHandoff(st)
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
	Logf("[%s] live at %ds of %s", st.ID, elapsed, e.Line)
	return true
}

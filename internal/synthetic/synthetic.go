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
	"github.com/rxavier/spica/internal/subsonic"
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
	opsMu   sync.Mutex
	ops     = map[string]*sync.Mutex{}
	nowFn   = time.Now
)

func Reset() {
	stateMu.Lock()
	states = map[string]*stateEntry{}
	stateMu.Unlock()
	opsMu.Lock()
	ops = map[string]*sync.Mutex{}
	opsMu.Unlock()
}

func lockFor(stationID string) *sync.Mutex {
	opsMu.Lock()
	defer opsMu.Unlock()
	l := ops[stationID]
	if l == nil {
		l = &sync.Mutex{}
		ops[stationID] = l
	}
	return l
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
		return nil
	}
	row, err := store.TrackByID(conn, id)
	if err != nil {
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
	artist, title := queue.SplitTitle(raw)
	hit, err := state.FindTrack(artist, title)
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

func pickFromPool(st *config.Station, lib *picker.Library) *picker.Pick {
	data, err := os.ReadFile(st.PoolFile())
	if err != nil {
		return nil
	}
	lines := splitLines(string(data))
	for _, line := range lines {
		trackID := subsonic.SongID(line)
		if trackID == "" {
			continue
		}
		row := rowForID(trackID)
		if row != nil {
			return &picker.Pick{Track: lib.Full(row), Reason: "Rotation", Strategy: "random"}
		}
	}
	return nil
}

func splitLines(s string) []string {
	lines := strings.Split(strings.ReplaceAll(s, "\r", ""), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

func choose(st *config.Station, lib *picker.Library, dir *directive.State, skipID string) *picker.Pick {
	if st.AlwaysPickVal {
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
		if err == nil && p != nil {
			return p
		}
	}
	return pickFromPool(st, lib)
}

func advance(st *config.Station, lib *picker.Library, start *float64) (*picker.Pick, error) {
	dir, err := directive.Load(st)
	if err != nil {
		Logf("[%s] load directive: %v", st.ID, err)
	}
	chosen := choose(st, lib, dir, "")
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
	if picked {
		_ = queue.RecordPick(st, track.ID, track.Title, track.Artist, chosen.Reason,
			presence.Reason(st.ID, 0), chosen.Detail())
	}
	if err := pool.SkipPast([]*config.Station{st}, track.ID, func(s string) { Logf("%s", s) }); err != nil {
		Logf("%v", err)
	}
	for _, line := range mixer.NowLines(st) {
		plays.Record(st, line)
	}
	line := track.Artist + " - " + track.Title
	if picked {
		plays.RecordTrack(st, track.ID, track.Title, track.Artist, nil, "")
	} else {
		src := "fallback_rotation"
		plays.RecordTrack(st, track.ID, track.Title, track.Artist, &src, "")
	}
	for _, old := range mixer.WriteNow(st, line) {
		plays.Record(st, old)
	}
	if info, err := os.Stat(st.NowFile()); err == nil {
		t := time.Unix(int64(startAt), int64((startAt-float64(int64(startAt)))*1e9))
		_ = info
		_ = os.Chtimes(st.NowFile(), t, t)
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
	if picked && dir != nil && chosen.DirectiveApplied {
		if err := directive.Advance(st, dir.Generation, track.ID); err != nil {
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

// SkipNow cuts the synthetic current track and advances straight to the next
// picker choice, without the skipped track.
func SkipNow(st *config.Station) (*picker.Pick, error) {
	op := lockFor(st.ID)
	op.Lock()
	defer op.Unlock()
	e := entryFor(st)
	if e.Mode != "synth" {
		return nil, fmt.Errorf("station is not synthetic")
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
			previous = queue.LatestUnskippedID(st, skipped)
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
	chosen := choose(st, lib, pickDir, skipped)
	if chosen == nil {
		return nil, fmt.Errorf("nothing playable")
	}
	if skipped != "" {
		if err := queue.MarkSkipped(st, skipped); err != nil {
			return nil, err
		}
	}
	committed := dir
	if committed != nil && skipped != "" {
		committed, err = directive.ReanchorOnSkip(st, skipped, previous, dir.Generation)
		if err != nil {
			return nil, err
		}
	}
	advanceDir := committed
	if !directive.Same(advanceDir, pickDir) {
		advanceDir = nil
	}
	at := now()
	return advanceWithChoice(st, lib, &at, chosen, advanceDir)
}

// Enter takes over a station that has just gone off air.
func Enter(st *config.Station) {
	op := lockFor(st.ID)
	op.Lock()
	defer op.Unlock()
	e := entryFor(st)
	if e.Mode == "synth" {
		return
	}
	lib, err := state.Library()
	if err != nil {
		return
	}
	at := now()
	queue.Clear(st)
	mixer.ClearWaiting(st)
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
	advance(st, lib, &at)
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
		return
	}
	for _, st := range stations {
		func() {
			defer func() {
				if r := recover(); r != nil {
					Logf("[%s] synthetic tick failed: %v", st.ID, r)
				}
			}()
			op := lockFor(st.ID)
			op.Lock()
			defer op.Unlock()
			e, ok := loadState(st.ID)
			if !ok || e.Mode != "synth" {
				return
			}
			at := now()
			if e.Duration <= 0 {
				if at >= e.RetryAt {
					lib, err := state.Library()
					if err == nil {
						advance(st, lib, &at)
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
				return
			}
			start := at
			if at-end <= 5 {
				start = end
			}
			advance(st, lib, &start)
		}()
	}
}

func discardHandoff(st *config.Station) {
	mixer.StopStage(st)
	_ = os.Remove(st.HandoffFile())
	queue.Clear(st)
	mixer.ClearWaiting(st)
}

func waitLiveLine(st *config.Station, line string, timeout float64) bool {
	if timeout == 0 {
		timeout = 2.0
	}
	deadline := time.Now().Add(time.Duration(timeout * float64(time.Second)))
	for time.Now().Before(deadline) {
		if mixer.LiveLine(st) == line {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// GoLive starts a listener stream at the synthetic current track's position.
func GoLive(st *config.Station, codec string) bool {
	op := lockFor(st.ID)
	op.Lock()
	defer op.Unlock()
	e := entryFor(st)
	if e.Mode != "synth" {
		return mixer.Start(st, codec)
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
	_ = atomic.Write(st.HandoffFile(), e.Line+"\n", nil)

	hadQueued := queue.Queued(st) != ""
	queue.Clear(st)
	waitingBefore := mixer.PendingRIDs(st)
	mixer.ClearWaiting(st)
	if hadQueued || len(waitingBefore) > 0 {
		time.Sleep(300 * time.Millisecond)
		mixer.ClearWaiting(st)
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
	contains := false
	for _, w := range waiting {
		if w == fmt.Sprintf("%d", rid) {
			contains = true
		}
	}
	if waiting == nil || contains {
		mixer.Skip(st)
	}
	if !waitLiveLine(st, e.Line, 2.0) {
		Logf("[%s] synthetic handoff did not switch the source", st.ID)
		discardHandoff(st)
		return false
	}
	mixer.StopStage(st)
	if !mixer.Start(st, codec) {
		Logf("[%s] synthetic handoff could not start the encoder", st.ID)
		mixer.Stop(st, codec)
		discardHandoff(st)
		return false
	}
	time.Sleep(100 * time.Millisecond)
	_ = os.Remove(st.HandoffFile())
	e.Mode = "live"
	e.LiveAt = now()
	e.RetryAt = 0
	storeState(st.ID, e)
	Logf("[%s] live at %ds of %s", st.ID, elapsed, e.Line)
	return true
}

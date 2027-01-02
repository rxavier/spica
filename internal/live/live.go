// Package live owns the on-air station state: mixer handoff, encoder startup
// and the live/off-air transition around the synthetic clock.
package live

import (
	"log"
	"os"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/cues"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/plays"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/synthetic"
)

type modeEntry struct {
	synthetic bool
	liveAt    float64
}

var (
	modeMu sync.RWMutex
	modes  = map[string]*modeEntry{}
	wakeCh = make(chan struct{}, 1)
)

func nowSeconds() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// Reset forgets every station's live/off-air mode and wake signal.
func Reset() {
	modeMu.Lock()
	modes = map[string]*modeEntry{}
	modeMu.Unlock()
	select {
	case <-wakeCh:
	default:
	}
}

// Wake signals the picker loop that a station just went live.
func Wake() <-chan struct{} { return wakeCh }

func signalWake() {
	select {
	case wakeCh <- struct{}{}:
	default:
	}
}

// IsSynthetic reports whether the station is currently off air.
func IsSynthetic(st *config.Station) bool {
	modeMu.RLock()
	defer modeMu.RUnlock()
	e, ok := modes[st.ID]
	return ok && e.synthetic
}

// RecentlyLive reports whether the station went live within seconds.
func RecentlyLive(st *config.Station, seconds float64) bool {
	if seconds == 0 {
		seconds = 5.0
	}
	modeMu.RLock()
	defer modeMu.RUnlock()
	e, ok := modes[st.ID]
	if !ok || e.synthetic || e.liveAt == 0 {
		return false
	}
	return nowSeconds()-e.liveAt < seconds
}

func ensureLive(st *config.Station) {
	modeMu.Lock()
	if _, ok := modes[st.ID]; !ok {
		modes[st.ID] = &modeEntry{}
	}
	modeMu.Unlock()
}

func markLive(st *config.Station) {
	modeMu.Lock()
	modes[st.ID] = &modeEntry{liveAt: nowSeconds()}
	modeMu.Unlock()
}

func markSynthetic(st *config.Station) {
	modeMu.Lock()
	modes[st.ID] = &modeEntry{synthetic: true}
	modeMu.Unlock()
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
					log.Printf("[%s] live startup failed: %v", st.ID, r)
					ensureLive(st)
				}
			}()
			if !confirmed {
				ensureLive(st)
				return
			}
			if _, _, live := icecast.LiveMount(snap, st); live {
				ensureLive(st)
			} else {
				enter(st, false)
			}
		}()
	}
}

// Enter takes over a station that has just gone off air.
func Enter(st *config.Station) {
	enter(st, true)
}

func enter(st *config.Station, syncNow bool) {
	unlock := state.LockStation(st.ID)
	defer unlock()
	if err := directive.Clear(st); err != nil {
		log.Printf("[%s] clear directive: %v", st.ID, err)
	}
	if IsSynthetic(st) {
		return
	}
	if syncNow {
		if err := plays.SyncNow(st); err != nil {
			log.Printf("[%s] record now before off air: %v", st.ID, err)
		}
	}
	if err := queue.Clear(st); err != nil {
		log.Printf("[%s] synthetic enter clear queue: %v", st.ID, err)
	}
	if !mixer.ClearWaiting(st) {
		log.Printf("[%s] synthetic enter clear waiting: mixer unavailable", st.ID)
	}
	if synthetic.EnterLocked(st) {
		markSynthetic(st)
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
		log.Printf("[%s] handoff cleanup: stop stage failed", st.ID)
	}
	if err := removeHandoffMarker(st); err != nil {
		log.Printf("[%s] handoff cleanup: remove marker: %v", st.ID, err)
	}
	if err := queue.Clear(st); err != nil {
		log.Printf("[%s] handoff cleanup: clear queue: %v", st.ID, err)
	}
	if !mixer.ClearWaiting(st) {
		log.Printf("[%s] handoff cleanup: clear waiting failed", st.ID)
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
	if !IsSynthetic(st) {
		started := mixer.Start(st, codec)
		if started {
			if err := plays.SyncNow(st); err != nil {
				log.Printf("[%s] record now before boundary: %v", st.ID, err)
			}
			onAirID, _, _ := queue.SplitNowLine(mixer.NowTail(st))
			if err := queue.MarkBoundary(st, onAirID); err != nil {
				log.Printf("[%s] boundary track: %v", st.ID, err)
			}
			markLive(st)
			signalWake()
		}
		return started
	}
	at := nowSeconds()
	e, ok := synthetic.EnsureCurrentLocked(st, at)
	if !ok {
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
		log.Printf("[%s] synthetic handoff marker: %v", st.ID, err)
		return false
	}
	completed := false
	encoderStarted := false
	defer func() {
		if completed {
			return
		}
		if encoderStarted && !mixer.Stop(st, codec) {
			log.Printf("[%s] handoff cleanup: stop encoder failed", st.ID)
		}
		discardHandoff(st)
	}()

	hadQueued := queue.Queued(st) != ""
	if err := queue.Clear(st); err != nil {
		log.Printf("[%s] synthetic handoff clear queue: %v", st.ID, err)
		return false
	}
	waitingBefore := mixer.PendingRIDs(st)
	if !mixer.ClearWaiting(st) {
		log.Printf("[%s] synthetic handoff clear waiting: mixer unavailable", st.ID)
		return false
	}
	if hadQueued || len(waitingBefore) > 0 {
		time.Sleep(300 * time.Millisecond)
		if !mixer.ClearWaiting(st) {
			log.Printf("[%s] synthetic handoff second clear waiting failed", st.ID)
		}
	}
	if !mixer.FlushAndSkip(st) {
		log.Printf("[%s] synthetic handoff could not clear the stale source", st.ID)
		return false
	}
	before := mixer.AllRIDs()
	if _, err := queue.Replace(st, uri, e.Line); err != nil {
		log.Printf("[%s] synthetic handoff could not queue: %v", st.ID, err)
		return false
	}
	if _, ok := mixer.WaitNewRequest(before, uri); !ok {
		log.Printf("[%s] synthetic handoff request was not ready", st.ID)
		return false
	}
	if !mixer.StartStage(st) {
		log.Printf("[%s] synthetic handoff could not start staging", st.ID)
		return false
	}
	if !waitLiveLine(st, e.TrackID, e.Line, 2.0) {
		log.Printf("[%s] synthetic handoff did not switch the source", st.ID)
		return false
	}
	if !mixer.StopStage(st) {
		log.Printf("[%s] synthetic handoff could not stop staging", st.ID)
		return false
	}
	if !mixer.Start(st, codec) {
		log.Printf("[%s] synthetic handoff could not start the encoder", st.ID)
		mixer.Stop(st, codec)
		return false
	}
	encoderStarted = true
	time.Sleep(100 * time.Millisecond)
	if err := removeHandoffMarker(st); err != nil {
		log.Printf("[%s] synthetic handoff could not remove marker: %v", st.ID, err)
		return false
	}
	if err := queue.MarkBoundary(st, e.TrackID); err != nil {
		log.Printf("[%s] boundary track: %v", st.ID, err)
	}
	if err := mixer.AppendNow(st, queue.NowLine(e.TrackID, e.Artist, e.Title), e.StartedAt); err != nil {
		log.Printf("[%s] record handoff now line: %v", st.ID, err)
	}
	markLive(st)
	synthetic.Clear(st)
	signalWake()
	completed = true
	log.Printf("[%s] live at %ds of %s", st.ID, elapsed, e.Line)
	return true
}

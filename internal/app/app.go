// Package app wires the picker process: models, background pick loop, synthetic
// clock and the HTTP surface.
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/air"
	"github.com/rxavier/spica/internal/bootstrap"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/models"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/plays"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/presence"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/station"
	"github.com/rxavier/spica/internal/stationruntime"
	"github.com/rxavier/spica/internal/subsonic"
	"github.com/rxavier/spica/internal/synthetic"
	"github.com/rxavier/spica/internal/web"
)

// rankerAdapter exposes models.Ranker through the picker's Scorer interface.
type rankerAdapter struct {
	r *models.Ranker
}

func (a *rankerAdapter) Score(context [][]float32, candidates [][]float32, chunk int) ([]float32, error) {
	ctxMatrix, err := models.MatrixFromRows(context)
	if err != nil {
		return nil, err
	}
	candMatrix, err := models.MatrixFromRows(candidates)
	if err != nil {
		return nil, err
	}
	return a.r.ScoreChunk(ctxMatrix, candMatrix, chunk)
}

// Wire installs the model/play lookup hooks shared across packages.
func Wire() {
	picker.LoadRanker = func(directory string) (picker.Scorer, error) {
		ranker, err := models.LoadRanker(directory)
		if err != nil {
			return nil, err
		}
		return &rankerAdapter{r: ranker}, nil
	}
	picker.RankerModelID = models.RankerModelID
	picker.TaggerModelID = models.TaggerModelID
	plays.SetLookup(plays.LookupFuncs{
		ByTitle: func(artist, title string) (plays.TrackInfo, bool, error) {
			row, err := state.FindTrack(artist, title)
			if err != nil || row == nil {
				return plays.TrackInfo{}, false, err
			}
			return plays.TrackInfo{ID: row.ID, Title: row.Title, Artist: row.Artist}, true, nil
		},
		ByID: func(id string) (plays.TrackInfo, bool, error) {
			row, err := state.FindTrackByID(id)
			if err != nil || row == nil {
				return plays.TrackInfo{}, false, err
			}
			return plays.TrackInfo{ID: row.ID, Title: row.Title, Artist: row.Artist}, true, nil
		},
	})
}

var (
	quietMu    sync.Mutex
	quietSince = map[string]time.Time{}
	indexMu    sync.Mutex
	indexStamp string
	loopRNG    = rand.New(rand.NewSource(time.Now().UnixNano()))
)

func closeIfSilent(st *config.Station, states map[string]icecast.MountState) map[string]bool {
	stopped := map[string]bool{}
	now := time.Now()
	for _, codec := range st.StreamSet {
		mount := st.MountFor(codec)
		key := st.ID + "/" + codec
		stateMount, ok := states[mount]
		if !ok || stateMount.Listeners > 0 {
			quietMu.Lock()
			delete(quietSince, key)
			quietMu.Unlock()
			continue
		}
		quietMu.Lock()
		since, seen := quietSince[key]
		if !seen {
			since = now
			quietSince[key] = now
		}
		quietMu.Unlock()
		if now.Sub(since) >= time.Duration(config.IdleStopS)*time.Second {
			if mixer.Stop(st, codec) {
				log.Printf("[%s] closed %s after %ds without listeners", st.ID, codec, config.IdleStopS)
				stopped[mount] = true
			}
			quietMu.Lock()
			delete(quietSince, key)
			quietMu.Unlock()
		}
	}
	return stopped
}

func loop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("loop error: %v", r)
				}
			}()
			runLoopIteration()
		}()
		timer := time.NewTimer(time.Duration(config.PollS) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-synthetic.Wake():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}
}

func runLoopIteration() {
	stamp := db.FileStamp(state.DBPath())
	indexMu.Lock()
	if stamp != indexStamp {
		if indexStamp != "" {
			state.ForgetTracks()
			log.Printf("index changed on disk — reloaded the track lookup")
		}
		indexStamp = stamp
	}
	indexMu.Unlock()
}

func stationBootID(stations []*config.Station) (string, error) {
	var last error
	for _, st := range stations {
		status, err := mixer.StationControlStatusFor(st.ID)
		if err == nil && status.BootID != "" {
			return status.BootID, nil
		}
		last = err
	}
	if last == nil {
		last = errors.New("no stations configured")
	}
	return "", fmt.Errorf("mixer station control unavailable (regenerate spica.liq and restart the mixer): %w", last)
}

func runtimeLoop(ctx context.Context, manager *stationruntime.Manager) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			stations, err := state.Stations()
			if err != nil {
				log.Printf("runtime loop: load stations: %v", err)
				continue
			}
			states := icecast.ListenStates()
			for _, st := range stations {
				listeners := icecast.TotalListeners(states, st)
				report := presence.Report(st.ID, listeners)
				if err := manager.Listen(st.ID, report.Listening); err != nil {
					log.Printf("[%s] runtime demand: %v", st.ID, err)
				}
			}
			if err := manager.Tick(); err != nil {
				log.Printf("station runtime tick: %v", err)
			}
		}
	}
}

func runStationIteration(st *config.Station, lib *picker.Library) {
	states := icecast.ListenStates()
	snapshotCurrent := icecast.SnapshotIsCurrent()
	if _, err := os.Stat(st.NowFile()); err == nil {
		if err := func() error {
			unlock := state.LockStation(st.ID)
			defer unlock()
			return plays.SyncNow(st)
		}(); err != nil {
			log.Printf("[%s] record now lines: %v", st.ID, err)
		}
	} else {
		observing := ""
		if _, ms, ok := icecast.LiveMount(states, st); ok {
			observing = ms.Title
		}
		func() {
			unlock := state.LockStation(st.ID)
			defer unlock()
			plays.Observe(st, observing)
		}()
	}
	stopped := closeIfSilent(st, states)
	if !synthetic.IsSynthetic(st) {
		remaining := false
		for _, m := range st.Mounts() {
			if !stopped[m] {
				if _, ok := states[m]; ok {
					remaining = true
				}
			}
		}
		offAir := len(stopped) > 0 && !remaining
		_, _, live := icecast.LiveMount(states, st)
		if !offAir && snapshotCurrent && !live && !synthetic.RecentlyLive(st, 5.0) {
			offAir = true
		}
		if offAir {
			synthetic.Enter(st)
		}
	}
	if synthetic.IsSynthetic(st) {
		air.LastUpdate(st.ID, map[string]any{"listeners": 0, "why": "off air — synthetic clock"})
		return
	}
	unlock := state.LockStation(st.ID)
	defer unlock()
	if queue.Queued(st) != "" {
		return
	}
	n := icecast.TotalListeners(states, st)
	_, _, live := icecast.LiveMount(states, st)
	allowPick := true
	if !st.AlwaysPickVal {
		if !live {
			air.LastUpdate(st.ID, map[string]any{"why": "off air — no mount"})
			return
		}
		report := presence.Report(st.ID, n)
		if !report.Listening {
			air.LastUpdate(st.ID, map[string]any{"listeners": n, "why": report.Reason})
			allowPick = false
		}
	}
	waiting := mixer.PendingURIs(st)
	queuedIDs := []string{}
	if waiting == nil {
		last := air.LastGet(st.ID)
		pushed, _ := last["pushed"].(float64)
		if pushed != 0 && float64(time.Now().UnixNano())/1e9-pushed < float64(config.PickCooldown) {
			return
		}
	} else {
		if len(waiting) >= config.KeepAhead {
			return
		}
		for _, uri := range waiting {
			if id := subsonic.SongID(uri); id != "" {
				queuedIDs = append(queuedIDs, id)
			}
		}
	}
	if allowPick {
		dir, err := directive.Load(st)
		if err != nil {
			log.Printf("[%s] load directive: %v", st.ID, err)
		}
		var pickOpts *picker.PickOptions
		if dir != nil {
			pickOpts = &picker.PickOptions{Directive: dir}
		}
		p, err := picker.PickNextWithOptions(lib, st, loopRNG, nil, queuedIDs, true, func(s string) { log.Print(s) }, pickOpts)
		if err != nil {
			log.Printf("[%s] pick failed: %v", st.ID, err)
		}
		if err == nil && p != nil {
			aired := air.AirPick(st, air.Pick{Track: p.Track, Reason: p.Reason, Detail: p.Detail()}, false, func(s string) { log.Print(s) })
			if !aired.OK {
				air.LastUpdate(st.ID, map[string]any{"listeners": n, "why": aired.Why})
				log.Printf("[%s] dropped a pick: %s is already waiting", st.ID, queue.Queued(st))
				return
			}
			if p.DirectiveUnusable && dir != nil {
				if err := directive.Clear(st); err != nil {
					log.Printf("[%s] clear unusable directive: %v", st.ID, err)
				}
			} else if dir != nil && p.DirectiveApplied {
				if err := directive.Advance(st, dir.Generation, p.Track.ID, p.ResetStyleAnchor); err != nil {
					log.Printf("[%s] advance directive: %v", st.ID, err)
				}
			}
			reason := p.Reason
			if len(reason) > 60 {
				reason = reason[:60]
			}
			log.Printf("[%s] queued %s — %s (%s)", st.ID, p.Track.Title, p.Track.Artist, reason)
			return
		}
		air.LastUpdate(st.ID, map[string]any{"listeners": n, "why": "pick failed — rotation continues"})
	}
	if !live && !st.AlwaysPickVal {
		return
	}
	queueGuardedRotation(st, lib, n)
}

func queueGuardedRotation(st *config.Station, lib *picker.Library, listeners int) {
	track, err := pool.SelectRotation(st, lib)
	if err != nil {
		air.LastUpdate(st.ID, map[string]any{"listeners": listeners, "why": "rotation selection failed"})
		log.Printf("[%s] select rotation: %v", st.ID, err)
		return
	}
	if track == nil {
		air.LastUpdate(st.ID, map[string]any{"listeners": listeners, "why": "nothing playable"})
		return
	}
	aired := air.AirRotation(st, track, func(s string) { log.Print(s) })
	if !aired.OK {
		air.LastUpdate(st.ID, map[string]any{"listeners": listeners, "why": aired.Why})
		log.Printf("[%s] dropped rotation %s — %s: %s", st.ID, track.Title, track.Artist, aired.Why)
		return
	}
	log.Printf("[%s] queued rotation %s — %s", st.ID, track.Title, track.Artist)
}

func syntheticLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("synthetic clock error: %v", r)
					}
				}()
				synthetic.TickAll()
			}()
		}
	}
}

func syncModels() {
	if err := models.SyncPinned(func(s string) { log.Print(s) }); err != nil {
		log.Printf("model sync failed: %v", err)
	}
}

func staleScriptWarnings(data string) []string {
	var out []string
	if !strings.Contains(data, "enable_autocue_metadata()") {
		out = append(out, "spica.liq does not enable autocue metadata; regenerate it (save a station or POST /liq) and restart the mixer — otherwise unscanned tracks are not trimmed and Liquidsoap does not honour the picker's cue metadata the same way")
	}
	if strings.Contains(data, `output.dummy(id="clock_`) {
		out = append(out, "spica.liq still contains its old clock_ output.dummy; regenerate it (save a station or POST /liq) and restart the mixer — the old script will run a second clock beside the synthetic one")
	}
	if strings.Contains(data, "crossfade(duration=3.0") &&
		!strings.Contains(data, "liq_handoff") {
		out = append(out, "spica.liq still crossfades synthetic handoffs; regenerate it (save a station or POST /liq) and restart the mixer — otherwise a listener hears the old parked track before the handoff cue")
	}
	return out
}

func warnStaleScript() {
	path := os.Getenv("SPICA_LIQ")
	if path == "" {
		path = config.ConfigDir + "/spica.liq"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, msg := range staleScriptWarnings(string(data)) {
		log.Print(msg)
	}
}

// Run starts the picker process until ctx is cancelled.
func Run(ctx context.Context) error {
	Wire()
	if _, err := bootstrap.Ensure(true); err != nil {
		return err
	}
	warnStaleScript()
	syncModels()
	conn, err := state.Conn()
	if err != nil {
		return err
	}
	if err := features.EnsureExistingStore(); err != nil {
		log.Printf("analysis store migration: %v", err)
	}
	if _, err := state.Library(); err != nil {
		return err
	}
	icecast.StartRefresherContext(ctx)
	stations, err := state.Stations()
	if err != nil {
		return err
	}
	if err := pool.ResumeAfterNowPlaying(conn, stations, func(s string) { log.Print(s) }); err != nil {
		log.Printf("pool: %v", err)
	}
	bootID, err := stationBootID(stations)
	if err != nil {
		return err
	}
	specs := make([]stationruntime.Spec, 0, len(stations))
	for _, st := range stations {
		specs = append(specs, stationruntime.Spec{
			Station: st,
			Port:    station.MixerPort{StationID: st.ID},
			BootID:  bootID,
			Events:  &stationruntime.LegacyEvents{Station: st, Logf: func(message string) { log.Print(message) }},
		})
	}
	manager, err := stationruntime.NewManager(specs, nil)
	if err != nil {
		return err
	}
	stationruntime.SetDefaultManager(manager)
	defer func() {
		stationruntime.SetDefaultManager(nil)
		manager.Close()
	}()
	if err := manager.Tick(); err != nil {
		log.Printf("station runtime initial tick: %v", err)
	}
	var loops sync.WaitGroup
	loops.Add(2)
	go func() {
		defer loops.Done()
		loop(ctx)
	}()
	go func() {
		defer loops.Done()
		runtimeLoop(ctx, manager)
	}()

	addr := os.Getenv("SPICA_LISTEN")
	if addr == "" {
		addr = ":8030"
	}
	server := &http.Server{
		Addr:              addr,
		Handler:           web.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		err := server.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		} else {
			errc <- nil
		}
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("web: shutdown: %v", err)
		}
		loops.Wait()
		mixer.CloseSession()
		return nil
	case err := <-errc:
		mixer.CloseSession()
		return err
	}
}

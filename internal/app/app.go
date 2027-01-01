// Package app wires the picker process: models, background pick loop, synthetic
// clock and the HTTP surface.
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/bootstrap"
	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/db"
	"github.com/rxavier/spica/internal/features"
	"github.com/rxavier/spica/internal/icecast"
	"github.com/rxavier/spica/internal/mixer"
	"github.com/rxavier/spica/internal/models"
	"github.com/rxavier/spica/internal/picker"
	"github.com/rxavier/spica/internal/plays"
	"github.com/rxavier/spica/internal/pool"
	"github.com/rxavier/spica/internal/presence"
	"github.com/rxavier/spica/internal/state"
	"github.com/rxavier/spica/internal/station"
	"github.com/rxavier/spica/internal/stationruntime"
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
	indexMu    sync.Mutex
	indexStamp string
)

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

func waitStationBootID(ctx context.Context, stations []*config.Station) (string, error) {
	deadline := time.Now().Add(20 * time.Second)
	var last error
	for {
		bootID, err := stationBootID(stations)
		if err == nil {
			return bootID, nil
		}
		last = err
		if time.Now().After(deadline) {
			return "", last
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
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
	bootID, err := waitStationBootID(ctx, stations)
	if err != nil {
		return err
	}
	specs := make([]stationruntime.Spec, 0, len(stations))
	for _, st := range stations {
		specs = append(specs, stationruntime.Spec{
			Station: st,
			Port:    station.MixerPort{StationID: st.ID, Station: st},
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

// Package icecast reads Icecast's status page on a timer into one shared snapshot
// of frozen mount states, so request handlers and the pick loop never wait on
// Icecast and never see a half-updated picture.
package icecast

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/jsonval"
)

// MountState is one mount's listeners and current title.
type MountState struct {
	Mount     string `json:"mount"`
	Listeners int    `json:"listeners"`
	Title     string `json:"title"`
}

// StaleS is how old a snapshot may be before it is no longer evidence about now.
var StaleS = math.Max(6.0, config.IcecastPollS*3)

const maxStatusBytes = 4 << 20

var (
	stateMu        sync.RWMutex
	snapshot       = map[string]MountState{}
	fetchedAt      time.Time
	lastRefreshErr string

	refreshMu       sync.Mutex
	refreshInFlight *refreshCall

	clientMu   sync.Mutex
	httpClient *http.Client

	refresherMu      sync.Mutex
	refresherStarted bool
)

type refreshCall struct {
	done chan struct{}
	out  map[string]MountState
}

func client() *http.Client {
	clientMu.Lock()
	defer clientMu.Unlock()
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Second}
	}
	return httpClient
}

func asList(source any) []any {
	if source == nil {
		return []any{}
	}
	if list, ok := source.([]any); ok {
		return list
	}
	return []any{source}
}

func previousSnapshot() map[string]MountState {
	stateMu.RLock()
	previous := snapshot
	stateMu.RUnlock()
	if previous == nil {
		return map[string]MountState{}
	}
	return previous
}

func fetchSnapshot() (map[string]MountState, error) {
	req, err := http.NewRequest(http.MethodGet, config.IcecastURL+"/status-json.xsl", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("status HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStatusBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxStatusBytes {
		return nil, fmt.Errorf("status response exceeds %d bytes", maxStatusBytes)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	icestats, _ := payload["icestats"].(map[string]any)
	out := make(map[string]MountState)
	if icestats != nil {
		for _, item := range asList(icestats["source"]) {
			src, ok := item.(map[string]any)
			if !ok {
				continue
			}
			listenURL := ""
			if v := src["listenurl"]; jsonval.Truthy(v) {
				listenURL = jsonval.String(v)
			}
			mount := ""
			if listenURL != "" {
				if idx := strings.LastIndex(listenURL, "/"); idx >= 0 {
					mount = "/" + listenURL[idx+1:]
				} else {
					mount = "/" + listenURL
				}
			}
			if mount == "" {
				continue
			}
			listeners := parseListeners(src["listeners"])
			title := ""
			if v := src["title"]; jsonval.Truthy(v) {
				title = jsonval.String(v)
			} else if v := src["yp_currently_playing"]; jsonval.Truthy(v) {
				title = jsonval.String(v)
			}
			out[mount] = MountState{Mount: mount, Listeners: listeners, Title: title}
		}
	}
	return out, nil
}

// Refresh reads the status page now and publishes it, returning the new snapshot
// or the previous one when Icecast could not be read. Concurrent callers share
// one in-flight fetch so an older response can never overwrite a newer one.
func Refresh() map[string]MountState {
	refreshMu.Lock()
	if call := refreshInFlight; call != nil {
		refreshMu.Unlock()
		<-call.done
		return call.out
	}
	call := &refreshCall{done: make(chan struct{})}
	refreshInFlight = call
	refreshMu.Unlock()

	out, err := fetchSnapshot()
	if err != nil {
		msg := err.Error()
		stateMu.Lock()
		changed := msg != lastRefreshErr
		lastRefreshErr = msg
		stateMu.Unlock()
		if changed {
			log.Printf("icecast: status refresh failed (%s): %v", config.IcecastURL, err)
		}
		if SnapshotIsCurrent() {
			call.out = previousSnapshot()
		} else {
			call.out = map[string]MountState{}
		}
	} else {
		stateMu.Lock()
		recovered := lastRefreshErr != ""
		lastRefreshErr = ""
		snapshot = out
		fetchedAt = time.Now()
		stateMu.Unlock()
		if recovered {
			log.Printf("icecast: status refresh recovered (%s)", config.IcecastURL)
		}
		call.out = out
	}
	close(call.done)

	refreshMu.Lock()
	refreshInFlight = nil
	refreshMu.Unlock()
	return call.out
}

func parseListeners(v any) int {
	if !jsonval.Truthy(v) {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return int(x)
	case float32:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
		if f, err := x.Float64(); err == nil {
			return int(f)
		}
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err == nil {
			return n
		}
	case bool:
		if x {
			return 1
		}
	}
	return 0
}

// Reset clears the cached status snapshot for tests.
func Reset() {
	stateMu.Lock()
	snapshot = map[string]MountState{}
	fetchedAt = time.Time{}
	lastRefreshErr = ""
	stateMu.Unlock()
}

// ListenStates returns the current snapshot; it never blocks or goes to Icecast.
func ListenStates() map[string]MountState {
	stateMu.RLock()
	defer stateMu.RUnlock()
	if fetchedAt.IsZero() || time.Since(fetchedAt) > time.Duration(StaleS*float64(time.Second)) {
		return map[string]MountState{}
	}
	return snapshot
}

// SnapshotIsCurrent is true after at least one successful read that has not gone
// stale.
func SnapshotIsCurrent() bool {
	stateMu.RLock()
	defer stateMu.RUnlock()
	return !fetchedAt.IsZero() &&
		time.Since(fetchedAt) <= time.Duration(StaleS*float64(time.Second))
}

// StartRefresher keeps the snapshot current from a background goroutine.
// Idempotent.
func StartRefresher() {
	StartRefresherContext(context.Background())
}

// StartRefresherContext is StartRefresher with cancellation.
func StartRefresherContext(ctx context.Context) {
	refresherMu.Lock()
	if refresherStarted {
		refresherMu.Unlock()
		return
	}
	refresherStarted = true
	refresherMu.Unlock()
	go func() {
		defer func() {
			refresherMu.Lock()
			refresherStarted = false
			refresherMu.Unlock()
		}()
		for {
			Refresh()
			poll := time.Duration(config.IcecastPollS * float64(time.Second))
			if poll < 0 {
				poll = 0
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(poll):
			}
		}
	}()
}

func stationMounts(station *config.Station) []string {
	if len(station.StreamSet) == 0 {
		return []string{station.MountFor(config.DefaultCodecs[0])}
	}
	return station.Mounts()
}

// LiveMount returns the first of the station's streams that is actually on air.
func LiveMount(states map[string]MountState, station *config.Station) (string, MountState, bool) {
	for _, mount := range stationMounts(station) {
		if state, ok := states[mount]; ok {
			return mount, state, true
		}
	}
	return "", MountState{}, false
}

// TotalListeners sums listeners across a station's mounts.
func TotalListeners(states map[string]MountState, station *config.Station) int {
	total := 0
	for _, mount := range stationMounts(station) {
		if state, ok := states[mount]; ok {
			total += state.Listeners
		}
	}
	return total
}

// Package icecast reads Icecast's status page on a timer into one shared snapshot
// of frozen mount states, so request handlers and the pick loop never wait on
// Icecast and never see a half-updated picture.
package icecast

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
)

// MountState is one mount's listeners and current title.
type MountState struct {
	Mount     string `json:"mount"`
	Listeners int    `json:"listeners"`
	Title     string `json:"title"`
}

// StaleS is how old a snapshot may be before it is no longer evidence about now.
var StaleS = math.Max(6.0, config.IcecastPollS*3)

var (
	stateMu   sync.RWMutex
	snapshot  = map[string]MountState{}
	fetchedAt time.Time

	clientMu   sync.Mutex
	httpClient *http.Client

	refresherMu      sync.Mutex
	refresherStarted bool
)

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

// Refresh reads the status page now and publishes it, returning the new snapshot
// or the previous one when Icecast could not be read.
func Refresh() map[string]MountState {
	stateMu.RLock()
	previous := snapshot
	stateMu.RUnlock()
	if previous == nil {
		previous = map[string]MountState{}
	}

	req, err := http.NewRequest(http.MethodGet, config.IcecastURL+"/status-json.xsl", nil)
	if err != nil {
		return previous
	}
	resp, err := client().Do(req)
	if err != nil {
		return previous
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return previous
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return previous
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return previous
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
			if v := src["listenurl"]; truthy(v) {
				listenURL = anyString(v)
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
			if v := src["title"]; truthy(v) {
				title = anyString(v)
			} else if v := src["yp_currently_playing"]; truthy(v) {
				title = anyString(v)
			}
			out[mount] = MountState{Mount: mount, Listeners: listeners, Title: title}
		}
	}
	stateMu.Lock()
	snapshot = out
	fetchedAt = time.Now()
	stateMu.Unlock()
	return out
}

func parseListeners(v any) int {
	if !truthy(v) {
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

func truthy(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case float32:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err == nil && f != 0
	default:
		return true
	}
}

func anyString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

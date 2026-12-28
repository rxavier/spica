package icecast

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
)

func resetIcecast() {
	stateMu.Lock()
	snapshot = map[string]MountState{}
	fetchedAt = time.Time{}
	lastRefreshErr = ""
	stateMu.Unlock()
	refreshMu.Lock()
	refreshInFlight = nil
	refreshMu.Unlock()
	clientMu.Lock()
	httpClient = nil
	clientMu.Unlock()
}

func setupServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	oldURL := config.IcecastURL
	config.IcecastURL = srv.URL
	resetIcecast()
	t.Cleanup(func() {
		srv.Close()
		config.IcecastURL = oldURL
		resetIcecast()
	})
	return srv
}

func writeJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func TestBadListenerCountDoesNotDropSnapshot(t *testing.T) {
	serveCount := 0
	setupServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status-json.xsl" {
			t.Errorf("path=%q", r.URL.Path)
		}
		serveCount++
		writeJSON(w, map[string]any{
			"icestats": map[string]any{"source": []any{
				map[string]any{"listenurl": "http://mixer:8000/example", "listeners": "not-a-number", "title": "Artist - Song"},
				map[string]any{"listenurl": "http://mixer:8000/all", "listeners": "3"},
			}},
		})
	})
	states := Refresh()
	if states["/example"].Listeners != 0 || states["/example"].Title != "Artist - Song" {
		t.Fatalf("example state=%+v", states["/example"])
	}
	if states["/all"].Listeners != 3 {
		t.Fatalf("all state=%+v", states["/all"])
	}
	if serveCount != 1 {
		t.Fatalf("serveCount=%d", serveCount)
	}
}

func TestSingleSourceObjectAndClientReuse(t *testing.T) {
	calls := 0
	setupServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeJSON(w, map[string]any{
			"icestats": map[string]any{"source": map[string]any{
				"listenurl": "http://mixer:8000/all", "listeners": 2,
			}},
		})
	})
	states := Refresh()
	if states["/all"].Listeners != 2 {
		t.Fatalf("states=%v", states)
	}
	Refresh()
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}
	if client() != client() {
		t.Fatalf("expected one shared client")
	}
}

func TestFailureKeepsPreviousSnapshotAndStaleness(t *testing.T) {
	fail := false
	setupServer(t, func(w http.ResponseWriter, r *http.Request) {
		if fail {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{
			"icestats": map[string]any{"source": map[string]any{
				"listenurl": "http://mixer:8000/all", "listeners": 2,
			}},
		})
	})
	// Before any fetch it is not current.
	if SnapshotIsCurrent() {
		t.Fatalf("fresh state must not be current")
	}
	states := Refresh()
	if len(states) != 1 || !SnapshotIsCurrent() {
		t.Fatalf("refresh failed")
	}
	fail = true
	previous := Refresh()
	if len(previous) != 1 || previous["/all"].Listeners != 2 {
		t.Fatalf("previous snapshot lost: %v", previous)
	}
	if got := ListenStates(); len(got) != 1 || got["/all"].Listeners != 2 {
		t.Fatalf("listen states=%v", got)
	}
	// Force stale.
	stateMu.Lock()
	fetchedAt = time.Now().Add(-time.Hour)
	stateMu.Unlock()
	if got := ListenStates(); len(got) != 0 {
		t.Fatalf("stale should be empty: %v", got)
	}
	if SnapshotIsCurrent() {
		t.Fatalf("stale should not be current")
	}
}

func TestRefreshCoalescesConcurrentCallers(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	setupServer(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		writeJSON(w, map[string]any{
			"icestats": map[string]any{"source": map[string]any{
				"listenurl": "http://mixer:8000/all", "listeners": 4,
			}},
		})
	})
	first := make(chan map[string]MountState, 1)
	go func() { first <- Refresh() }()
	<-entered
	second := make(chan map[string]MountState, 1)
	secondStarted := make(chan struct{})
	go func() {
		close(secondStarted)
		second <- Refresh()
	}()
	<-secondStarted
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent refresh made %d HTTP calls, want 1", got)
	}
	close(release)
	got1 := <-first
	got2 := <-second
	if got1["/all"].Listeners != 4 || got2["/all"].Listeners != 4 {
		t.Fatalf("responses = %v / %v", got1, got2)
	}
	if calls.Load() != 1 {
		t.Fatalf("HTTP calls = %d, want 1", calls.Load())
	}
}

func TestOversizedStatusResponseKeepsPreviousSnapshot(t *testing.T) {
	var big atomic.Bool
	setupServer(t, func(w http.ResponseWriter, r *http.Request) {
		if big.Load() {
			_, _ = w.Write([]byte(`{"icestats":{"pad":"` + strings.Repeat("x", maxStatusBytes+1) + `"}}`))
			return
		}
		writeJSON(w, map[string]any{
			"icestats": map[string]any{"source": map[string]any{
				"listenurl": "http://mixer:8000/all", "listeners": 3,
			}},
		})
	})
	if got := Refresh(); got["/all"].Listeners != 3 {
		t.Fatalf("initial refresh = %v", got)
	}
	big.Store(true)
	got := Refresh()
	if got["/all"].Listeners != 3 {
		t.Fatalf("oversized response replaced snapshot: %v", got)
	}
}

func TestStartRefresherTwiceStartsOneLoop(t *testing.T) {
	var hits atomic.Int32
	setupServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		writeJSON(w, map[string]any{"icestats": map[string]any{}})
	})
	oldPoll := config.IcecastPollS
	config.IcecastPollS = 10
	t.Cleanup(func() { config.IcecastPollS = oldPoll })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	StartRefresherContext(ctx)
	StartRefresherContext(ctx)
	deadline := time.Now().Add(time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := hits.Load(); got != 1 {
		t.Fatalf("hits=%d want 1", got)
	}
	cancel()
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		refresherMu.Lock()
		started := refresherStarted
		refresherMu.Unlock()
		if !started {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("refresher did not stop")
}

func TestLiveMountAndTotalListeners(t *testing.T) {
	states := map[string]MountState{
		"/example.opus": {Mount: "/example.opus", Listeners: 2},
		"/example.mp3":  {Mount: "/example.mp3", Listeners: 3},
	}
	st := &config.Station{ID: "example", Name: "E", StreamSet: []string{"mp3", "opus"}}
	mount, state, ok := LiveMount(states, st)
	if !ok || mount != "/example.mp3" || state.Listeners != 3 {
		t.Fatalf("live mount=%q %+v %v", mount, state, ok)
	}
	if got := TotalListeners(states, st); got != 5 {
		t.Fatalf("total=%d", got)
	}
	// A station literal without StreamSet defaults to mp3.
	plain := &config.Station{ID: "example", Name: "E"}
	if _, _, ok := LiveMount(states, plain); !ok {
		t.Fatalf("expected default mp3 mount to match")
	}
}

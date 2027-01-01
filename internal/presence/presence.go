// Package presence tracks who is actually listening: browser heartbeats, relay
// sessions still reading bytes, and foreign connections straight to the mount.
package presence

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"sync"
	"time"
)

const (
	// HeartbeatS is how long a heartbeat keeps a browser "listening".
	HeartbeatS = 60.0
	// StallS is how long a relay client without bytes is paused, not listening.
	StallS = 45.0
)

var browserMarks = []string{"mozilla", "chrome", "safari", "firefox", "edg/", "webkit", "opera"}

type relaySession struct {
	kind string
	last float64
}

// Summary is the relay session counts returned by RelaySummary.
type Summary struct {
	All     int `json:"all"`
	Reading int `json:"reading"`
	Players int `json:"players"`
}

// Reading is one reading of whether anyone listens and why.
type Reading struct {
	Listening bool   `json:"listening"`
	Reason    string `json:"reason"`
}

// State holds the presence maps behind a mutex so web handlers, the relay and the
// pick loop can share them safely.
type State struct {
	mu        sync.Mutex
	lastHeard map[string]float64
	stopped   map[string]bool
	sessions  map[string]map[string]*relaySession
}

// NewState returns an empty presence state.
func NewState() *State {
	return &State{
		lastHeard: make(map[string]float64),
		stopped:   make(map[string]bool),
		sessions:  make(map[string]map[string]*relaySession),
	}
}

// Reset forgets every heartbeat and relay session.
func (s *State) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastHeard = make(map[string]float64)
	s.stopped = make(map[string]bool)
	s.sessions = make(map[string]map[string]*relaySession)
}

func nowSeconds() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// Heard records a fresh browser heartbeat for a station unless the listener
// explicitly stopped playback.
func (s *State) Heard(stationID string) {
	s.mu.Lock()
	if !s.stopped[stationID] {
		s.lastHeard[stationID] = nowSeconds()
	}
	s.mu.Unlock()
}

// Stopped records an explicit client stop and suppresses stale heartbeats until
// a new relay/play starts.
func (s *State) Stopped(stationID string) {
	s.mu.Lock()
	s.stopped[stationID] = true
	delete(s.lastHeard, stationID)
	s.mu.Unlock()
}

// HeartbeatAge is seconds since the last heartbeat (huge when never heard).
func (s *State) HeartbeatAge(stationID string) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return nowSeconds() - s.lastHeard[stationID]
}

// RelayOpen starts a relay session and returns its token.
func (s *State) RelayOpen(stationID, userAgent string) string {
	ua := strings.ToLower(userAgent)
	kind := "player"
	for _, mark := range browserMarks {
		if strings.Contains(ua, mark) {
			kind = "browser"
			break
		}
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic(err)
	}
	token := hex.EncodeToString(raw[:])
	s.mu.Lock()
	delete(s.stopped, stationID)
	sessions := s.sessions[stationID]
	if sessions == nil {
		sessions = make(map[string]*relaySession)
		s.sessions[stationID] = sessions
	}
	sessions[token] = &relaySession{kind: kind, last: nowSeconds()}
	s.mu.Unlock()
	return token
}

// RelayTick marks that a chunk went out to a relay client.
func (s *State) RelayTick(stationID, token string) {
	s.mu.Lock()
	if sessions := s.sessions[stationID]; sessions != nil {
		if session := sessions[token]; session != nil {
			session.last = nowSeconds()
		}
	}
	s.mu.Unlock()
}

// RelayClose ends a relay session.
func (s *State) RelayClose(stationID, token string) {
	s.mu.Lock()
	if sessions := s.sessions[stationID]; sessions != nil {
		delete(sessions, token)
		if len(sessions) == 0 {
			delete(s.sessions, stationID)
		}
	}
	s.mu.Unlock()
}

// RelaySummary counts relay sessions, currently-reading sessions, and players.
func (s *State) RelaySummary(stationID string) Summary {
	now := nowSeconds()
	s.mu.Lock()
	defer s.mu.Unlock()
	open := s.sessions[stationID]
	out := Summary{All: len(open)}
	for _, session := range open {
		if now-session.last <= StallS {
			out.Reading++
			if session.kind == "player" {
				out.Players++
			}
		}
	}
	return out
}

// Report combines the three signals into one reading.
func (s *State) Report(stationID string, mountListeners int) Reading {
	summary := s.RelaySummary(stationID)
	external := mountListeners - summary.All
	if external < 0 {
		external = 0
	}
	if s.HeartbeatAge(stationID) <= HeartbeatS {
		return Reading{Listening: true, Reason: "listening (page open)"}
	}
	if summary.Reading > 0 {
		return Reading{Listening: true, Reason: "listening (player connected)"}
	}
	if external > 0 {
		return Reading{Listening: true, Reason: "listening (external player)"}
	}
	if summary.All > 0 {
		return Reading{Listening: false, Reason: "idle (client paused)"}
	}
	return Reading{Listening: false, Reason: "idle (nobody listening)"}
}

// Listening reports whether somebody plausibly listens right now.
func (s *State) Listening(stationID string, mountListeners int) bool {
	return s.Report(stationID, mountListeners).Listening
}

// Reason is the reason string of the current reading.
func (s *State) Reason(stationID string, mountListeners int) string {
	return s.Report(stationID, mountListeners).Reason
}

var defaultState = NewState()

// Heard records a heartbeat in the package-wide state.
func Heard(stationID string) { defaultState.Heard(stationID) }

// HeartbeatAge returns seconds since the last heartbeat.
func HeartbeatAge(stationID string) float64 { return defaultState.HeartbeatAge(stationID) }

// RelayOpen starts a relay session in the package-wide state.
func RelayOpen(stationID, userAgent string) string {
	return defaultState.RelayOpen(stationID, userAgent)
}

// RelayTick marks progress for a relay session.
func RelayTick(stationID, token string) { defaultState.RelayTick(stationID, token) }

// RelayClose ends a relay session.
func RelayClose(stationID, token string) { defaultState.RelayClose(stationID, token) }

// RelaySummary counts relay sessions in the package-wide state.
func RelaySummary(stationID string) Summary { return defaultState.RelaySummary(stationID) }

// Report combines the presence signals in the package-wide state.
func Report(stationID string, mountListeners int) Reading {
	return defaultState.Report(stationID, mountListeners)
}

// Listening reports whether anyone is plausibly listening.
func Listening(stationID string, mountListeners int) bool {
	return defaultState.Listening(stationID, mountListeners)
}

// Reason returns the presence reason string.
func Reason(stationID string, mountListeners int) string {
	return defaultState.Reason(stationID, mountListeners)
}

// Stopped records an explicit client stop in the package-wide state.
func Stopped(stationID string) { defaultState.Stopped(stationID) }

// Reset clears the package-wide state.
func Reset() { defaultState.Reset() }

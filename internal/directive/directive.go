// Package directive stores the admin's sticky pick directive for one station:
// an energy shift or a style change that applies to the next few picks.
package directive

import (
	"encoding/json"
	"log"
	"os"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/atomic"
	"github.com/rxavier/spica/internal/config"
)

const (
	KindEnergy = "energy"
	KindStyle  = "style"

	DirUp   = "up"
	DirDown = "down"
)

// State is the persisted directive for one station.
type State struct {
	Kind        string `json:"kind"`
	Direction   string `json:"direction,omitempty"`
	ReferenceID string `json:"reference_id"`
	AnchorID    string `json:"anchor_id,omitempty"`
	Remaining   int    `json:"remaining"`
	Generation  int64  `json:"generation"`
}

// AdvanceTarget returns the persisted state to advance after a skip pick, or
// nil when no directive should be advanced. picked is the copy used to choose
// the pick; committed is what ReanchorOnSkip returned. A generation change is
// only accepted when the skip actually re-anchored the directive.
func AdvanceTarget(previous, picked, committed *State, skipped, previousID string) *State {
	if previous == nil || picked == nil || committed == nil || !sameCommand(committed, picked) {
		return nil
	}
	reanchored := false
	if skipped != "" {
		probe := *previous
		reanchored = probe.OnSkip(skipped, previousID)
	}
	if reanchored != (committed.Generation != previous.Generation) {
		return nil
	}
	return committed
}

func sameCommand(a, b *State) bool {
	return a.Kind == b.Kind && a.Direction == b.Direction &&
		a.ReferenceID == b.ReferenceID && a.AnchorID == b.AnchorID &&
		a.Remaining == b.Remaining
}

// Active reports whether the directive still applies.
func (s *State) Active() bool {
	if s == nil || s.Remaining <= 0 || s.ReferenceID == "" {
		return false
	}
	switch s.Kind {
	case KindEnergy:
		return s.Direction == DirUp || s.Direction == DirDown
	case KindStyle:
		return true
	}
	return false
}

// Label is the human-readable name used by the console and pick reasons.
func (s *State) Label() string {
	if s == nil {
		return ""
	}
	switch s.Kind {
	case KindEnergy:
		if s.Direction == DirDown {
			return "Energy down"
		}
		return "Energy up"
	case KindStyle:
		return "Style change"
	}
	return s.Kind
}

var (
	mu             sync.Mutex
	lastGeneration int64
)

func nextGeneration() int64 {
	now := time.Now().UnixNano()
	if now <= lastGeneration {
		now = lastGeneration + 1
	}
	lastGeneration = now
	return now
}

// Load returns the active directive, or nil when none is stored. A corrupt file
// is cleared so it cannot wedge skipping or spam the pick loop.
func Load(station *config.Station) (*State, error) {
	mu.Lock()
	defer mu.Unlock()
	return loadLocked(station)
}

func readRawLocked(station *config.Station) (*State, error) {
	path := station.DirectiveFile()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		log.Printf("directive: clearing corrupt %s: %v", path, err)
		_ = os.Remove(path)
		return nil, nil
	}
	return &state, nil
}

func loadLocked(station *config.Station) (*State, error) {
	state, err := readRawLocked(station)
	if err != nil || state == nil {
		return state, err
	}
	if !state.Active() {
		// A consumed directive is kept at Remaining=0 so a displaced queued
		// pick can still refund its step; other inactive shapes are removed.
		if state.Remaining > 0 || state.ReferenceID == "" {
			_ = os.Remove(station.DirectiveFile())
		}
		return nil, nil
	}
	return state, nil
}

func writeRawLocked(station *config.Station, state State) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return atomic.WriteBytes(station.DirectiveFile(), append(data, '\n'), nil)
}

// Save validates and persists a new directive generation.
func Save(station *config.Station, state State) (State, error) {
	mu.Lock()
	defer mu.Unlock()
	return saveLocked(station, state, true)
}

func saveLocked(station *config.Station, state State, mint bool) (State, error) {
	if !state.Active() {
		return State{}, os.ErrInvalid
	}
	if mint || state.Generation == 0 {
		state.Generation = nextGeneration()
	}
	data, err := json.Marshal(state)
	if err != nil {
		return State{}, err
	}
	if err := atomic.WriteBytes(station.DirectiveFile(), append(data, '\n'), nil); err != nil {
		return State{}, err
	}
	return state, nil
}

// Clear removes the directive file.
func Clear(station *config.Station) error {
	mu.Lock()
	defer mu.Unlock()
	return removeLocked(station)
}

// Restore puts back a previously loaded state, preserving its generation, or
// removes the directive when previous is nil.
func Restore(station *config.Station, previous *State) error {
	mu.Lock()
	defer mu.Unlock()
	if previous == nil {
		return removeLocked(station)
	}
	_, err := saveLocked(station, *previous, false)
	return err
}

func removeLocked(station *config.Station) error {
	err := os.Remove(station.DirectiveFile())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Advance consumes one pick from the same directive generation, recording the
// first style pick as the anchor (or replacing a stale one when resetAnchor is
// set). Concurrent picks share the generation and both count; a directive
// replaced by the admin has a new generation and is left alone.
func Advance(station *config.Station, generation int64, pickedID string, resetAnchor bool) error {
	mu.Lock()
	defer mu.Unlock()
	state, err := loadLocked(station)
	if err != nil || state == nil || state.Generation != generation {
		return err
	}
	if state.Kind == KindStyle && (state.AnchorID == "" || resetAnchor) {
		state.AnchorID = pickedID
	}
	state.Remaining--
	if state.Remaining <= 0 {
		state.Remaining = 0
		return writeRawLocked(station, *state)
	}
	_, err = saveLocked(station, *state, false)
	return err
}

// Refund returns one consumed step when a queued directive pick is displaced
// before it airs, clearing a style anchor that pointed at the displaced pick.
func Refund(station *config.Station, generation int64, displacedID string) error {
	mu.Lock()
	defer mu.Unlock()
	state, err := readRawLocked(station)
	if err != nil || state == nil || state.Generation != generation {
		return err
	}
	state.Remaining++
	if state.Kind == KindStyle && state.AnchorID == displacedID {
		state.AnchorID = ""
	}
	return writeRawLocked(station, *state)
}

// OnSkip drops a skipped track from the directive's references. It returns
// true when the directive changed.
func (s *State) OnSkip(skippedID, previousID string) bool {
	if s == nil || skippedID == "" {
		return false
	}
	changed := false
	if s.ReferenceID == skippedID {
		if previousID == "" || previousID == skippedID {
			s.Remaining = 0
		} else {
			s.ReferenceID = previousID
		}
		changed = true
	}
	if s.AnchorID == skippedID {
		s.AnchorID = ""
		changed = true
	}
	return changed
}

// ReanchorOnSkip applies OnSkip only if the directive still has the expected
// generation, so a concurrent admin change is not overwritten.
func ReanchorOnSkip(station *config.Station, skippedID, previousID string, generation int64) (*State, error) {
	mu.Lock()
	defer mu.Unlock()
	state, err := loadLocked(station)
	if err != nil || state == nil || state.Generation != generation {
		return state, err
	}
	if !state.OnSkip(skippedID, previousID) {
		return state, nil
	}
	if !state.Active() {
		return nil, removeLocked(station)
	}
	saved, err := saveLocked(station, *state, true)
	if err != nil {
		return nil, err
	}
	return &saved, nil
}

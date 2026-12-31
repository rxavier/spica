package stationruntime

import (
	"fmt"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/station"
)

// Spec describes one station runtime owned by a Manager.
type Spec struct {
	Station  *config.Station
	Port     station.TransportPort
	BootID   string
	Selector station.Selector
	Events   station.RuntimeEvents
	Now      func() time.Time
	Policy   station.Policy
}

// Manager owns one station.Runtime per station and advances all of them.
type Manager struct {
	mu       sync.Mutex
	order    []string
	runtimes map[string]*station.Runtime
	stations map[string]*config.Station
}

var (
	defaultMu      sync.RWMutex
	defaultManager *Manager
)

// SetDefaultManager installs the process-wide station runtime manager used by
// web handlers.
func SetDefaultManager(m *Manager) {
	defaultMu.Lock()
	defaultManager = m
	defaultMu.Unlock()
}

// DefaultManager returns the process-wide manager, if initialized.
func DefaultManager() *Manager {
	defaultMu.RLock()
	defer defaultMu.RUnlock()
	return defaultManager
}

// StartListening marks station demand active and ticks the runtime until the
// source is attached or a short timeout elapses.
func (m *Manager) StartListening(stationID string) (bool, error) {
	rt := m.Runtime(stationID)
	if rt == nil {
		return false, fmt.Errorf("unknown station runtime %q", stationID)
	}
	if err := rt.Listen(true); err != nil {
		return false, err
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		if err := rt.Tick(); err != nil {
			return false, err
		}
		tr, err := rt.Transport()
		if err != nil {
			return false, err
		}
		if tr.Phase == station.TransportAttached {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, fmt.Errorf("timed out attaching station %s", stationID)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// EnsureListening is the package-level convenience used by web handlers.
func EnsureListening(stationID string) (bool, error) {
	m := DefaultManager()
	if m == nil {
		return false, fmt.Errorf("station runtime not initialized")
	}
	return m.StartListening(stationID)
}

// NewManager builds station runtimes from specs. The order of specs is kept for
// deterministic ticks.
func NewManager(specs []Spec, now func() time.Time) (*Manager, error) {
	m := &Manager{
		runtimes: make(map[string]*station.Runtime, len(specs)),
		stations: make(map[string]*config.Station, len(specs)),
	}
	for _, spec := range specs {
		if spec.Station == nil || spec.Station.ID == "" {
			return nil, fmt.Errorf("station runtime spec is missing station")
		}
		if _, exists := m.runtimes[spec.Station.ID]; exists {
			m.Close()
			return nil, fmt.Errorf("duplicate station runtime %q", spec.Station.ID)
		}
		policy := spec.Policy
		if policy.IdleGrace == 0 {
			policy.IdleGrace = time.Duration(config.IdleStopS) * time.Second
		}
		if len(policy.Codecs) == 0 {
			if len(spec.Station.StreamSet) > 0 {
				policy.Codecs = append([]string(nil), spec.Station.StreamSet...)
			} else {
				policy.Codecs = append([]string(nil), config.DefaultCodecs...)
			}
		}
		policy.PickOffAir = spec.Station.AlwaysPickVal
		machine := station.NewMachine(spec.Station.ID, policy)
		clock := spec.Now
		if clock == nil {
			clock = now
		}
		if clock == nil {
			clock = time.Now
		}
		selector := spec.Selector
		if selector == nil {
			selector = &PickerSelector{Station: spec.Station}
		}
		rt := station.NewRuntime(machine, spec.Port, spec.BootID, selector, clock)
		if spec.Events != nil {
			rt.SetEvents(spec.Events)
		}
		m.runtimes[spec.Station.ID] = rt
		m.stations[spec.Station.ID] = spec.Station
		m.order = append(m.order, spec.Station.ID)
	}
	return m, nil
}

// Close stops every station runtime actor.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rt := range m.runtimes {
		rt.Close()
	}
	m.runtimes = make(map[string]*station.Runtime)
	m.stations = make(map[string]*config.Station)
	m.order = nil
}

// Runtime returns the runtime for a station.
func (m *Manager) Runtime(stationID string) *station.Runtime {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runtimes[stationID]
}

// StationIDs returns station ids in deterministic tick order.
func (m *Manager) StationIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.order...)
}

// Tick advances every station runtime once after syncing persisted operator
// directives into each actor.
func (m *Manager) Tick() error {
	m.mu.Lock()
	order := append([]string(nil), m.order...)
	type item struct {
		id string
		rt *station.Runtime
		st *config.Station
	}
	items := make([]item, 0, len(order))
	for _, id := range order {
		if rt := m.runtimes[id]; rt != nil {
			items = append(items, item{id: id, rt: rt, st: m.stations[id]})
		}
	}
	m.mu.Unlock()
	var first error
	for _, it := range items {
		var dir *station.Directive
		if it.st != nil {
			if loaded, err := directive.Load(it.st); err == nil && loaded != nil && loaded.Active() {
				dir = &station.Directive{
					Generation:  loaded.Generation,
					Kind:        loaded.Kind,
					Direction:   loaded.Direction,
					ReferenceID: loaded.ReferenceID,
					AnchorID:    loaded.AnchorID,
					Remaining:   loaded.Remaining,
				}
			}
		}
		_ = it.rt.SetDirective(dir)
		if err := it.rt.Tick(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// SetDirective sets or clears the actor directive immediately.
func (m *Manager) SetDirective(stationID string, dir *station.Directive) error {
	rt := m.Runtime(stationID)
	if rt == nil {
		return fmt.Errorf("unknown station runtime %q", stationID)
	}
	return rt.SetDirective(dir)
}

// ReplaceNext replaces the queued next slot with a fresh selection.
func (m *Manager) ReplaceNext(stationID string) error {
	rt := m.Runtime(stationID)
	if rt == nil {
		return fmt.Errorf("unknown station runtime %q", stationID)
	}
	return rt.ReplaceNext()
}

// ReplaceNextWith replaces the queued next slot with an explicit slot.
func (m *Manager) ReplaceNextWith(stationID string, slot station.Slot) error {
	rt := m.Runtime(stationID)
	if rt == nil {
		return fmt.Errorf("unknown station runtime %q", stationID)
	}
	return rt.ReplaceNextWith(slot)
}

// ConvertDirective converts the persisted directive file state to the runtime
// domain type.
func ConvertDirective(d *directive.State) *station.Directive {
	if d == nil || !d.Active() {
		return nil
	}
	return &station.Directive{
		Generation:  d.Generation,
		Kind:        d.Kind,
		Direction:   d.Direction,
		ReferenceID: d.ReferenceID,
		AnchorID:    d.AnchorID,
		Remaining:   d.Remaining,
	}
}

// Diagnostics returns runtime diagnostics for one station.
func (m *Manager) Diagnostics(stationID string) (station.Diagnostics, error) {
	rt := m.Runtime(stationID)
	if rt == nil {
		return station.Diagnostics{}, fmt.Errorf("unknown station runtime %q", stationID)
	}
	return rt.Diagnostics()
}

// Skip asks the station runtime to skip its current slot.
func (m *Manager) Skip(stationID string) (*station.SkipResult, error) {
	rt := m.Runtime(stationID)
	if rt == nil {
		return nil, fmt.Errorf("unknown station runtime %q", stationID)
	}
	return rt.Skip()
}

// SkipStation asks the default manager to skip one station.
func SkipStation(stationID string) (*station.SkipResult, error) {
	m := DefaultManager()
	if m == nil {
		return nil, fmt.Errorf("station runtime not initialized")
	}
	return m.Skip(stationID)
}

// Listen updates effective listening demand for one station.
func (m *Manager) Listen(stationID string, active bool) error {
	rt := m.Runtime(stationID)
	if rt == nil {
		return fmt.Errorf("unknown station runtime %q", stationID)
	}
	return rt.Listen(active)
}

// Hold sets or clears an operator attachment hold for one station.
func (m *Manager) Hold(stationID string, active bool) error {
	rt := m.Runtime(stationID)
	if rt == nil {
		return fmt.Errorf("unknown station runtime %q", stationID)
	}
	return rt.Hold(active)
}

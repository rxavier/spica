package stationruntime

import (
	"fmt"
	"sync"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/jsonval"
	"github.com/rxavier/spica/internal/queue"
	"github.com/rxavier/spica/internal/state"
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
	Adopt    *Adoption
}

// Adoption describes a healthy live mixer source recovered at startup.
type Adoption struct {
	Slot          station.Slot
	StartedAt     time.Time
	Offset        time.Duration
	BootID        string
	Token         string
	ObservedToken string
	Generation    uint64
}

type runtimeMeta struct {
	port     station.TransportPort
	selector station.Selector
	events   station.RuntimeEvents
	now      func() time.Time
	policy   station.Policy
}

// Manager owns one station.Runtime per station and advances all of them.
type Manager struct {
	mu       sync.Mutex
	tickMu   sync.Mutex
	order    []string
	runtimes map[string]*station.Runtime
	stations map[string]*config.Station
	metas    map[string]*runtimeMeta
	bootID   string
	factory  func(*config.Station, string) Spec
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

// SetStationFactory installs the builder used when station config adds a new
// station at runtime.
func (m *Manager) SetStationFactory(fn func(*config.Station, string) Spec) {
	m.mu.Lock()
	m.factory = fn
	m.mu.Unlock()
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
		unlock := state.LockStation(stationID)
		err := rt.Tick()
		unlock()
		if err != nil {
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

// StartStation requests an attachment hold without faking listening demand or
// handing selection authority to the picker. The hold clears when a real
// listener arrives or after the idle lease elapses.
func (m *Manager) StartStation(stationID string) (bool, error) {
	return m.StartStationCodec(stationID, "")
}

// StartStationCodec requests a warm-start hold for one codec without faking
// listener demand or granting picker authority.
func (m *Manager) StartStationCodec(stationID, codec string) (bool, error) {
	rt := m.Runtime(stationID)
	if rt == nil {
		return false, fmt.Errorf("unknown station runtime %q", stationID)
	}
	if err := rt.HoldTimedCodec("start", codec, time.Duration(config.IdleStopS)*time.Second); err != nil {
		return false, err
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		unlock := state.LockStation(stationID)
		err := rt.Tick()
		unlock()
		if err != nil {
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

// StartStation asks the default manager to set a warm-start hold.
func StartStation(stationID string) (bool, error) {
	return StartStationCodec(stationID, "")
}

// StartStationCodec asks the default manager to set a warm-start hold for one
// codec.
func StartStationCodec(stationID, codec string) (bool, error) {
	m := DefaultManager()
	if m == nil {
		return false, fmt.Errorf("station runtime not initialized")
	}
	return m.StartStationCodec(stationID, codec)
}

// RequestCodec records demand for one encoder mount, starting it on an
// already-attached source or including it in a new attach.
func (m *Manager) RequestCodec(stationID, codec string) error {
	rt := m.Runtime(stationID)
	if rt == nil {
		return nil
	}
	return rt.AddCodecDemand(codec, 1)
}

// ReleaseCodec releases a previously requested encoder demand hint.
func (m *Manager) ReleaseCodec(stationID, codec string) error {
	rt := m.Runtime(stationID)
	if rt == nil {
		return nil
	}
	return rt.AddCodecDemand(codec, -1)
}

// RequestCodec asks the default manager to add codec demand.
func RequestCodec(stationID, codec string) error {
	m := DefaultManager()
	if m == nil {
		return nil
	}
	return m.RequestCodec(stationID, codec)
}

// ReleaseCodec asks the default manager to release codec demand.
func ReleaseCodec(stationID, codec string) error {
	m := DefaultManager()
	if m == nil {
		return nil
	}
	return m.ReleaseCodec(stationID, codec)
}

// EnsureListening is the package-level convenience used by web handlers.
func EnsureListening(stationID string) (bool, error) {
	m := DefaultManager()
	if m == nil {
		return false, fmt.Errorf("station runtime not initialized")
	}
	return m.StartListening(stationID)
}

func resolvedPolicy(spec Spec) station.Policy {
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
	return policy
}

func policyForStation(st *config.Station, base station.Policy) station.Policy {
	p := base
	if p.IdleGrace == 0 {
		p.IdleGrace = time.Duration(config.IdleStopS) * time.Second
	}
	if len(st.StreamSet) > 0 {
		p.Codecs = append([]string(nil), st.StreamSet...)
	} else if len(p.Codecs) == 0 {
		p.Codecs = append([]string(nil), config.DefaultCodecs...)
	}
	p.PickOffAir = st.AlwaysPickVal
	return p
}

func historySeeds(st *config.Station, adopted *Adoption) []station.HistorySeed {
	if st == nil {
		return nil
	}
	const maxEntries = 200
	entries, err := queue.RecentE(st, maxEntries)
	if err != nil || len(entries) == 0 {
		return nil
	}
	if adopted != nil && len(entries) > 0 {
		last := entries[len(entries)-1]
		if id, _ := last["id"].(string); id == adopted.Slot.TrackID {
			entries = entries[:len(entries)-1]
		}
	}
	seeds := make([]station.HistorySeed, 0, len(entries))
	for _, entry := range entries {
		id, _ := entry["id"].(string)
		if id == "" {
			continue
		}
		source, _ := entry["source"].(string)
		origin := station.OriginPicker
		if source == "fallback_rotation" {
			origin = station.OriginRotation
		}
		seeds = append(seeds, station.HistorySeed{
			TrackID:     id,
			Origin:      origin,
			Skipped:     jsonval.Truthy(entry["skipped"]),
			YearEscape:  jsonval.Truthy(entry["year_escape"]),
			StyleEscape: jsonval.Truthy(entry["style_escape"]),
		})
	}
	return seeds
}

func (m *Manager) createLocked(spec Spec) (*station.Runtime, error) {
	if spec.Station == nil || spec.Station.ID == "" {
		return nil, fmt.Errorf("station runtime spec is missing station")
	}
	id := spec.Station.ID
	if _, exists := m.runtimes[id]; exists {
		return nil, fmt.Errorf("duplicate station runtime %q", id)
	}
	policy := resolvedPolicy(spec)
	machine := station.NewMachine(id, policy)
	if loaded, err := directive.Load(spec.Station); err == nil && loaded != nil && loaded.Active() {
		machine.SetDirective(ConvertDirective(loaded))
	}
	clock := spec.Now
	if clock == nil {
		clock = time.Now
	}
	seeds := historySeeds(spec.Station, spec.Adopt)
	if len(seeds) > 0 {
		machine.SeedHistory(seeds)
	}
	if spec.Adopt != nil {
		a := spec.Adopt
		activeToken := a.ObservedToken
		if activeToken == "" {
			activeToken = a.Token
		}
		now := clock()
		if err := machine.AdoptCurrent(a.Slot, a.StartedAt, a.Offset, now, a.BootID, activeToken, a.Generation); err != nil {
			return nil, err
		}
		machine.SetControllerToken(a.Token)
		machine.SetListening(true, now)
	}
	selector := spec.Selector
	if selector == nil {
		selector = &PickerSelector{Station: spec.Station}
	}
	rt := station.NewRuntime(machine, spec.Port, spec.BootID, selector, clock)
	if spec.Events != nil {
		rt.SetEvents(spec.Events)
	}
	if spec.Adopt != nil {
		_ = rt.SetGeneration(spec.Adopt.Generation)
	}
	// Hydrated history and adopted sources must not be re-announced as new
	// starts by the first tick.
	rt.SuppressExistingEvents()
	m.runtimes[id] = rt
	m.stations[id] = spec.Station
	m.metas[id] = &runtimeMeta{
		port:     spec.Port,
		selector: selector,
		events:   spec.Events,
		now:      clock,
		policy:   spec.Policy,
	}
	if spec.BootID != "" && m.bootID == "" {
		m.bootID = spec.BootID
	}
	return rt, nil
}

// NewManager builds station runtimes from specs. The order of specs is kept for
// deterministic ticks.
func NewManager(specs []Spec, now func() time.Time) (*Manager, error) {
	m := &Manager{
		runtimes: make(map[string]*station.Runtime, len(specs)),
		stations: make(map[string]*config.Station, len(specs)),
		metas:    make(map[string]*runtimeMeta, len(specs)),
	}
	for _, spec := range specs {
		if spec.Now == nil {
			spec.Now = now
		}
		if spec.Station == nil || spec.Station.ID == "" {
			m.Close()
			return nil, fmt.Errorf("station runtime spec is missing station")
		}
		if _, exists := m.runtimes[spec.Station.ID]; exists {
			m.Close()
			return nil, fmt.Errorf("duplicate station runtime %q", spec.Station.ID)
		}
		if _, err := m.createLocked(spec); err != nil {
			m.Close()
			return nil, err
		}
		m.order = append(m.order, spec.Station.ID)
	}
	return m, nil
}

// SyncStations reconciles the manager with the current station configuration:
// removed or renamed stations are closed, existing runtimes receive updated
// policy/station pointers, and new stations get runtimes from the factory.
func (m *Manager) SyncStations(stations []*config.Station) error {
	m.tickMu.Lock()
	defer m.tickMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	wanted := make(map[string]*config.Station, len(stations))
	for _, st := range stations {
		if st == nil || st.ID == "" {
			continue
		}
		wanted[st.ID] = st
	}
	var closing []*station.Runtime
	for id, rt := range m.runtimes {
		if _, ok := wanted[id]; !ok {
			closing = append(closing, rt)
			delete(m.runtimes, id)
			delete(m.stations, id)
			delete(m.metas, id)
		}
	}
	for _, rt := range closing {
		rt.Close()
	}
	newOrder := make([]string, 0, len(stations))
	for _, st := range stations {
		if st == nil || st.ID == "" {
			continue
		}
		newOrder = append(newOrder, st.ID)
		if rt, ok := m.runtimes[st.ID]; ok {
			oldSt := m.stations[st.ID]
			m.stations[st.ID] = st
			meta := m.metas[st.ID]
			if meta == nil {
				continue
			}
			if setter, ok := meta.selector.(interface{ SetStation(*config.Station) }); ok && oldSt != st {
				setter.SetStation(st)
			}
			if meta.events != nil {
				if setter, ok := meta.events.(interface{ SetStation(*config.Station) }); ok && oldSt != st {
					setter.SetStation(st)
				}
			}
			_ = rt.SetPolicy(policyForStation(st, meta.policy))
			continue
		}
		if m.factory == nil {
			return fmt.Errorf("no station runtime factory configured for %q", st.ID)
		}
		spec := m.factory(st, m.bootID)
		spec.Station = st
		if spec.BootID == "" {
			spec.BootID = m.bootID
		}
		if _, err := m.createLocked(spec); err != nil {
			return err
		}
	}
	m.order = newOrder
	return nil
}

// SyncDefaultStations reloads station config and reconciles the default
// manager's runtimes.
func SyncDefaultStations() error {
	m := DefaultManager()
	if m == nil {
		return nil
	}
	stations, err := state.ReloadStations()
	if err != nil {
		return err
	}
	return m.SyncStations(stations)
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
	m.metas = make(map[string]*runtimeMeta)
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

// Tick advances every station runtime once. Station control mutations and each
// station tick are serialized by the same per-station lock.
func (m *Manager) Tick() error {
	m.tickMu.Lock()
	defer m.tickMu.Unlock()
	m.mu.Lock()
	order := append([]string(nil), m.order...)
	type item struct {
		id string
		rt *station.Runtime
	}
	items := make([]item, 0, len(order))
	for _, id := range order {
		if rt := m.runtimes[id]; rt != nil {
			items = append(items, item{id: id, rt: rt})
		}
	}
	m.mu.Unlock()
	var first error
	for _, it := range items {
		unlock := state.LockStation(it.id)
		err := it.rt.Tick()
		unlock()
		if err != nil && first == nil {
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

// Skip asks the station runtime to skip its current slot and reanchors or
// clears any persisted directive that referenced the skipped track.
func (m *Manager) Skip(stationID string) (*station.SkipResult, error) {
	rt := m.Runtime(stationID)
	if rt == nil {
		return nil, fmt.Errorf("unknown station runtime %q", stationID)
	}
	res, err := rt.Skip()
	if err != nil || res == nil || !res.Cut || res.SkippedTrackID == "" {
		return res, err
	}
	m.mu.Lock()
	st := m.stations[stationID]
	m.mu.Unlock()
	if st != nil {
		if dir, derr := directive.Load(st); derr == nil && dir != nil {
			previous, _ := queue.LatestUnskippedID(st, res.SkippedTrackID)
			if reanchored, rerr := directive.ReanchorOnSkip(st, res.SkippedTrackID, previous, dir.Generation); rerr == nil {
				_ = rt.SetDirective(ConvertDirective(reanchored))
			}
		}
	}
	return res, nil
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

package stationruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
	"github.com/rxavier/spica/internal/directive"
	"github.com/rxavier/spica/internal/station"
)

type managerClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *managerClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *managerClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type managerPort struct {
	mu        sync.Mutex
	attaches  []station.AttachRequest
	detaches  []station.DetachRequest
	enqueues  []station.EnqueueRequest
	observeFn func() (station.TransportObservation, error)
}

func (p *managerPort) Attach(_ context.Context, req station.AttachRequest) station.AttachResult {
	p.mu.Lock()
	p.attaches = append(p.attaches, req)
	p.mu.Unlock()
	return station.AttachResult{
		BootID: req.BootID, Generation: req.Generation, Token: req.Token,
		SlotID: req.Slot.ID, ObservedOffset: req.Offset,
	}
}

func (p *managerPort) Detach(_ context.Context, req station.DetachRequest) station.DetachResult {
	p.mu.Lock()
	p.detaches = append(p.detaches, req)
	p.mu.Unlock()
	return station.DetachResult{BootID: req.BootID, Generation: req.Generation, Clean: true}
}

func (p *managerPort) Enqueue(_ context.Context, req station.EnqueueRequest) error {
	p.mu.Lock()
	p.enqueues = append(p.enqueues, req)
	p.mu.Unlock()
	return nil
}

func (p *managerPort) Observe(_ context.Context) (station.TransportObservation, error) {
	p.mu.Lock()
	fn := p.observeFn
	p.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return station.TransportObservation{}, nil
}

type managerSelector struct {
	mu     sync.Mutex
	tracks []string
}

func (s *managerSelector) Select(_ context.Context, _ station.SelectionInput) (station.Slot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.tracks) == 0 {
		return station.Slot{}, errors.New("no tracks")
	}
	id := s.tracks[0]
	s.tracks = s.tracks[1:]
	return station.Slot{
		TrackID: id,
		URI:     "http://example/" + id,
		Cue:     station.CueSnapshot{EffectiveDuration: 100 * time.Second},
	}, nil
}

func TestManagerOwnsAndTicksStationRuntimes(t *testing.T) {
	clk := &managerClock{t: time.Unix(1000, 0)}
	p1, p2 := &managerPort{}, &managerPort{}
	s1, s2 := &managerSelector{tracks: []string{"a1", "a2", "a3"}}, &managerSelector{tracks: []string{"b1", "b2"}}
	st1 := &config.Station{ID: "one", Name: "One", AlwaysPickVal: true}
	st2 := &config.Station{ID: "two", Name: "Two"}
	m, err := NewManager([]Spec{
		{Station: st1, Port: p1, BootID: "boot", Selector: s1, Now: clk.Now},
		{Station: st2, Port: p2, BootID: "boot", Selector: s2, Now: clk.Now},
	}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if ids := m.StationIDs(); len(ids) != 2 || ids[0] != "one" || ids[1] != "two" {
		t.Fatalf("station order = %v", ids)
	}
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"one", "two"} {
		snap, err := m.Runtime(id).Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		if snap.Current == nil || len(snap.Queued) != 1 {
			t.Fatalf("%s timeline after tick: current=%+v queued=%+v", id, snap.Current, snap.Queued)
		}
	}
	if err := m.Listen("one", true); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tr, _ := m.Runtime("one").Transport()
		if tr.Phase == station.TransportAttached {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	tr, _ := m.Runtime("one").Transport()
	if tr.Phase != station.TransportAttached {
		t.Fatalf("one did not attach: %+v", tr)
	}
	p2.mu.Lock()
	attachesTwo := len(p2.attaches)
	p2.mu.Unlock()
	if attachesTwo != 0 {
		t.Fatalf("two attached without demand: %d", attachesTwo)
	}
	if _, err := NewManager([]Spec{
		{Station: st1, Port: p1, Selector: s1},
		{Station: st1, Port: p1, Selector: s1},
	}, clk.Now); err == nil {
		t.Fatal("duplicate runtime spec accepted")
	}
}

func TestManagerSyncStationsUpdatesPolicyAddsAndRemovesRuntimes(t *testing.T) {
	clk := &managerClock{t: time.Unix(1000, 0)}
	p1, p2 := &managerPort{}, &managerPort{}
	st1 := &config.Station{ID: "one", Name: "One", AlwaysPickVal: false, StreamSet: []string{"mp3"}}
	st2 := &config.Station{ID: "two", Name: "Two", StreamSet: []string{"mp3"}}
	m, err := NewManager([]Spec{
		{Station: st1, Port: p1, BootID: "boot", Selector: &managerSelector{tracks: []string{"a1", "a2"}}, Now: clk.Now},
		{Station: st2, Port: p2, BootID: "boot", Selector: &managerSelector{tracks: []string{"b1", "b2"}}, Now: clk.Now},
	}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	st3 := &config.Station{ID: "three", Name: "Three", AlwaysPickVal: true, StreamSet: []string{"opus"}}
	m.SetStationFactory(func(st *config.Station, boot string) Spec {
		return Spec{
			Station:  st,
			Port:     &managerPort{},
			BootID:   boot,
			Selector: &managerSelector{tracks: []string{"c1", "c2"}},
			Now:      clk.Now,
		}
	})
	// Edit existing policy and add/remove stations in one sync.
	edited := *st1
	edited.AlwaysPickVal = true
	edited.StreamSet = []string{"opus"}
	if err := m.SyncStations([]*config.Station{&edited, st3}); err != nil {
		t.Fatal(err)
	}
	if m.Runtime("two") != nil {
		t.Fatal("removed station runtime still present")
	}
	if m.Runtime("three") == nil || m.Runtime("one") == nil {
		t.Fatalf("station runtimes after sync missing: ids=%v", m.StationIDs())
	}
	diag, err := m.Diagnostics("one")
	if err != nil {
		t.Fatal(err)
	}
	if !diag.Product.Pick {
		t.Fatalf("edited always_pick did not reach runtime policy: %+v", diag.Product)
	}
	if tr := diag.Transport; tr.Phase != "" && tr.Phase != station.TransportParked {
		t.Fatalf("unexpected transport after sync: %+v", tr)
	}
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	snap, _ := m.Runtime("three").Snapshot()
	if snap.Current == nil || len(snap.Queued) != 1 {
		t.Fatalf("new station did not tick: current=%+v queued=%+v", snap.Current, snap.Queued)
	}
}

func TestManagerTickDoesNotClobberInMemoryDirective(t *testing.T) {
	clk := &managerClock{t: time.Unix(1000, 0)}
	st := &config.Station{ID: "one", Name: "One", AlwaysPickVal: true}
	m, err := NewManager([]Spec{
		{Station: st, Port: &managerPort{}, BootID: "boot", Selector: &managerSelector{tracks: []string{"a1", "a2", "a3"}}, Now: clk.Now},
	}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	dir := &station.Directive{Generation: 4, Kind: "style", ReferenceID: "ref", Remaining: 2}
	if err := m.SetDirective("one", dir); err != nil {
		t.Fatal(err)
	}
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	diag, _ := m.Diagnostics("one")
	if diag.Directive == nil || diag.Directive.Generation != 4 || diag.Directive.Remaining != 2 {
		t.Fatalf("tick clobbered in-memory directive: %+v", diag.Directive)
	}
}

type managerEvents struct {
	started []station.SlotID
	heard   []station.SlotID
}

func (e *managerEvents) SlotCommitted(station.Slot) {}
func (e *managerEvents) SlotStarted(slot station.Slot, _ station.Airing) {
	e.started = append(e.started, slot.ID)
}
func (e *managerEvents) SlotHeard(slot station.Slot, _ station.Airing) {
	e.heard = append(e.heard, slot.ID)
}
func (e *managerEvents) SlotSkipped(station.Slot, station.Airing) {}

func TestManagerAdoptsLiveSourceWithoutCutOrDuplicateStart(t *testing.T) {
	clk := &managerClock{t: time.Unix(1000, 0)}
	port := &managerPort{}
	events := &managerEvents{}
	st := &config.Station{ID: "one", Name: "One", AlwaysPickVal: true}
	adopted := station.Slot{
		ID:      "s-7",
		TrackID: "t1",
		URI:     "http://example/t1",
		Origin:  station.OriginPicker,
		Cue:     station.CueSnapshot{EffectiveDuration: 180 * time.Second},
	}
	m, err := NewManager([]Spec{{
		Station:  st,
		Port:     port,
		BootID:   "boot-1",
		Selector: &managerSelector{tracks: []string{"t2", "t3"}},
		Events:   events,
		Now:      clk.Now,
		Adopt: &Adoption{
			Slot:          adopted,
			StartedAt:     clk.Now().Add(-10 * time.Second),
			Offset:        10 * time.Second,
			BootID:        "boot-1",
			Token:         "ctl-token",
			ObservedToken: "obs-token",
			Generation:    5,
		},
	}}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		port.mu.Lock()
		n := len(port.enqueues)
		port.mu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	port.mu.Lock()
	attaches, detaches, enqueues := len(port.attaches), len(port.detaches), len(port.enqueues)
	var enqGeneration uint64
	if len(port.enqueues) > 0 {
		enqGeneration = port.enqueues[0].Generation
	}
	port.mu.Unlock()
	if attaches != 0 || detaches != 0 {
		t.Fatalf("adopted source was cut: attach=%d detach=%d", attaches, detaches)
	}
	if enqueues != 1 || enqGeneration != 6 {
		t.Fatalf("next enqueue after adoption = count %d gen %d, want 1/6", enqueues, enqGeneration)
	}
	snap, _ := m.Runtime("one").Snapshot()
	if snap.Current == nil || snap.Current.ID != "s-7" || snap.Current.TrackID != "t1" {
		t.Fatalf("adopted current changed: %+v", snap.Current)
	}
	if len(events.started) != 0 {
		t.Fatalf("adoption emitted duplicate start events: %v", events.started)
	}
	diag, _ := m.Diagnostics("one")
	if diag.Transport.Phase != station.TransportAttached || diag.Transport.ControllerToken != "ctl-token" || diag.Transport.ActiveSlot != "s-7" {
		t.Fatalf("transport after adoption = %+v", diag.Transport)
	}
}

func TestManagerHydratesHistoryAndSuppressesDuplicateAdoptionStart(t *testing.T) {
	st, cleanup := setupSelectorFixture(t)
	defer cleanup()
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	history := `{"t":"2026-01-01T00:00:00Z","id":"t1","title":"One","artist":"A","source":"picker","why":"Ranker","year_escape":true}` + "\n" +
		`{"t":"2026-01-01T00:03:00Z","id":"t2","title":"Two","artist":"B","source":"fallback_rotation","why":""}` + "\n"
	if err := os.WriteFile(st.HistoryFile(), []byte(history), 0o644); err != nil {
		t.Fatal(err)
	}
	events := &managerEvents{}
	slot := station.Slot{ID: "s-7", TrackID: "t2", URI: "http://example/t2", Origin: station.OriginRotation, Cue: station.CueSnapshot{EffectiveDuration: 120 * time.Second}}
	m, err := NewManager([]Spec{{
		Station:  st,
		Port:     &managerPort{},
		BootID:   "boot-1",
		Selector: &managerSelector{tracks: []string{"t1", "t2"}},
		Events:   events,
		Adopt: &Adoption{
			Slot: slot, StartedAt: time.Now().Add(-5 * time.Second), Offset: 5 * time.Second,
			BootID: "boot-1", Token: "ctl", ObservedToken: "obs", Generation: 2,
		},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	snap, err := m.Runtime(st.ID).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Airings) != 2 || snap.Airings[0].TrackID != "t1" || snap.Airings[1].TrackID != "t2" {
		t.Fatalf("hydrated airings = %+v", snap.Airings)
	}
	if picks := snap.PickerSelections(); len(picks) != 1 || picks[0].TrackID != "t1" || !picks[0].YearEscape {
		t.Fatalf("hydrated picker selections = %+v", picks)
	}
	if len(events.started) != 0 {
		t.Fatalf("adoption emitted start events: %v", events.started)
	}
}

func TestManagerStartStationHoldDoesNotFakeListeningOrPickerAuthority(t *testing.T) {
	clk := &managerClock{t: time.Unix(1000, 0)}
	st := &config.Station{ID: "one", Name: "One", AlwaysPickVal: false, StreamSet: []string{"mp3"}}
	m, err := NewManager([]Spec{{
		Station:  st,
		Port:     &managerPort{},
		BootID:   "boot",
		Selector: &managerSelector{tracks: []string{"a1", "a2", "a3"}},
		Now:      clk.Now,
	}}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	started, err := m.StartStation("one")
	if err != nil || !started {
		t.Fatalf("StartStation = %v, %v", started, err)
	}
	diag, _ := m.Diagnostics("one")
	if diag.Product.Listening {
		t.Fatalf("warm start faked listening: %+v", diag.Product)
	}
	if diag.Plan.Effective != station.AuthorityRotation {
		t.Fatalf("warm start granted picker authority: %+v", diag.Plan)
	}
	if err := m.Listen("one", true); err != nil {
		t.Fatal(err)
	}
	diag, _ = m.Diagnostics("one")
	if !diag.Product.Listening || diag.Plan.Effective != station.AuthorityPicker {
		t.Fatalf("real listening did not restore picker authority: %+v plan=%+v", diag.Product, diag.Plan)
	}
}

func TestManagerSeededHistoryDoesNotEmitNewStartEvents(t *testing.T) {
	st, cleanup := setupSelectorFixture(t)
	defer cleanup()
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	history := `{"t":"2026-01-01T00:00:00Z","id":"t1","title":"One","artist":"A","source":"picker","why":"Ranker"}` + "\n"
	if err := os.WriteFile(st.HistoryFile(), []byte(history), 0o644); err != nil {
		t.Fatal(err)
	}
	events := &managerEvents{}
	m, err := NewManager([]Spec{{
		Station:  st,
		Port:     &managerPort{},
		BootID:   "boot",
		Selector: &managerSelector{tracks: []string{"t2", "t1"}},
		Events:   events,
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	if len(events.started) != 1 || events.started[0] == "h-1" {
		t.Fatalf("seeded history emitted as new start: %+v", events.started)
	}
}

func TestManagerSkipReanchorsDirectiveFromSkippedReference(t *testing.T) {
	st, cleanup := setupSelectorFixture(t)
	defer cleanup()
	if err := os.MkdirAll(filepath.Dir(st.HistoryFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	history := `{"t":"2026-01-01T00:00:00Z","id":"t0","title":"Zero","artist":"Z","source":"picker","why":"Ranker"}` + "\n" +
		`{"t":"2026-01-01T00:03:00Z","id":"t1","title":"One","artist":"A","source":"picker","why":"Ranker"}` + "\n"
	if err := os.WriteFile(st.HistoryFile(), []byte(history), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager([]Spec{{
		Station:  st,
		Port:     &managerPort{},
		BootID:   "boot",
		Selector: &managerSelector{tracks: []string{"t1", "t2", "t3"}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Tick(); err != nil {
		t.Fatal(err)
	}
	saved, err := directive.Save(st, directive.State{Kind: directive.KindEnergy, Direction: directive.DirUp, ReferenceID: "t1", Remaining: 3})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetDirective("s", ConvertDirective(&saved)); err != nil {
		t.Fatal(err)
	}
	res, err := m.Skip("s")
	if err != nil || !res.Cut || res.SkippedTrackID != "t1" {
		t.Fatalf("skip result = %+v err=%v", res, err)
	}
	persisted, err := directive.Load(st)
	if err != nil || persisted == nil {
		t.Fatalf("persisted directive after skip = %+v, %v", persisted, err)
	}
	if persisted.ReferenceID != "t0" || persisted.Remaining != 3 || persisted.Generation == saved.Generation {
		t.Fatalf("directive was not reanchored from skipped track: %+v (was %+v)", persisted, saved)
	}
	diag, _ := m.Diagnostics("s")
	if diag.Directive == nil || diag.Directive.ReferenceID != "t0" || diag.Directive.Generation != persisted.Generation {
		t.Fatalf("actor directive not synced after reanchor: %+v", diag.Directive)
	}
}

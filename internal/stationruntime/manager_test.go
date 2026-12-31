package stationruntime

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rxavier/spica/internal/config"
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

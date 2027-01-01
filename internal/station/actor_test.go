package station

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakePort struct {
	mu        sync.Mutex
	attaches  []AttachRequest
	detaches  []DetachRequest
	enqueues  []EnqueueRequest
	observes  int
	attachFn  func(AttachRequest) AttachResult
	detachFn  func(DetachRequest) DetachResult
	enqueueFn func(EnqueueRequest) error
	observeFn func() (TransportObservation, error)
	skipFn    func(SkipRequest) error
	skips     []SkipRequest
	clearFn   func(ClearWaitingRequest) error
	clearFns  []ClearWaitingRequest
	mountFn   func(MountRequest) error
	mounts    []MountRequest
}

func (p *fakePort) Attach(_ context.Context, req AttachRequest) AttachResult {
	p.mu.Lock()
	p.attaches = append(p.attaches, req)
	fn := p.attachFn
	p.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return AttachResult{
		BootID:         req.BootID,
		Generation:     req.Generation,
		Token:          req.Token,
		SlotID:         req.Slot.ID,
		ObservedOffset: req.Offset,
	}
}

func (p *fakePort) Detach(_ context.Context, req DetachRequest) DetachResult {
	p.mu.Lock()
	p.detaches = append(p.detaches, req)
	fn := p.detachFn
	p.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return DetachResult{BootID: req.BootID, Generation: req.Generation, Clean: true}
}

func (p *fakePort) Enqueue(_ context.Context, req EnqueueRequest) error {
	p.mu.Lock()
	p.enqueues = append(p.enqueues, req)
	fn := p.enqueueFn
	p.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return nil
}

func (p *fakePort) Skip(_ context.Context, req SkipRequest) error {
	p.mu.Lock()
	p.skips = append(p.skips, req)
	fn := p.skipFn
	p.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return nil
}

func (p *fakePort) skipRequests() []SkipRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]SkipRequest(nil), p.skips...)
}

func (p *fakePort) ClearWaiting(_ context.Context, req ClearWaitingRequest) error {
	p.mu.Lock()
	p.clearFns = append(p.clearFns, req)
	fn := p.clearFn
	p.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return nil
}

func (p *fakePort) SetMount(_ context.Context, req MountRequest) error {
	p.mu.Lock()
	p.mounts = append(p.mounts, req)
	fn := p.mountFn
	p.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return nil
}

func (p *fakePort) mountRequests() []MountRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]MountRequest(nil), p.mounts...)
}

func (p *fakePort) clearRequests() []ClearWaitingRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ClearWaitingRequest(nil), p.clearFns...)
}

func (p *fakePort) Observe(_ context.Context) (TransportObservation, error) {
	p.mu.Lock()
	p.observes++
	fn := p.observeFn
	p.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return TransportObservation{}, nil
}

func (p *fakePort) enqueueRequests() []EnqueueRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]EnqueueRequest(nil), p.enqueues...)
}

func (p *fakePort) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.attaches), len(p.detaches)
}

func (p *fakePort) attachRequests() []AttachRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]AttachRequest(nil), p.attaches...)
}

func (p *fakePort) detachRequests() []DetachRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]DetachRequest(nil), p.detaches...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestActorAttachesOnListenAndDetachesAfterGrace(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second, Codecs: []string{"mp3"}})
	port := &fakePort{}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()

	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached
	})
	attaches := port.attachRequests()
	if len(attaches) != 1 {
		t.Fatalf("attaches = %d, want 1", len(attaches))
	}
	req := attaches[0]
	if req.Slot.ID != "s1" || req.BootID != "boot-1" || req.Offset != 0 || req.Token == "" || req.Generation == 0 {
		t.Fatalf("attach request = %+v", req)
	}
	snap, _ := actor.Snapshot()
	if len(snap.Airings) != 1 || !snap.Airings[0].Heard || !snap.Airings[0].OffAir {
		t.Fatalf("airings = %+v", snap.Airings)
	}

	clk.Add(10 * time.Second)
	if err := actor.Listen(false); err != nil {
		t.Fatal(err)
	}
	if err := actor.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if _, detaches := port.counts(); detaches != 0 {
		t.Fatalf("detached during grace: %d", detaches)
	}
	clk.Add(91 * time.Second)
	if err := actor.Reconcile(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "parked after grace", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportParked
	})
	if a, d := port.counts(); a != 1 || d != 1 {
		t.Fatalf("operations attach=%d detach=%d", a, d)
	}
}

func TestActorDirtyGateCleansBeforeAttach(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	m.SetSourceDirty("parked request")
	port := &fakePort{}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached after clean", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached
	})
	if a, d := port.counts(); a != 1 || d != 1 {
		t.Fatalf("operations attach=%d detach=%d", a, d)
	}
	det := port.detachRequests()
	if len(det) != 1 || det[0].Reason != "clean" {
		t.Fatalf("detach requests = %+v", det)
	}
	att := port.attachRequests()
	if len(att) != 1 || att[0].Offset != 0 {
		t.Fatalf("attach requests = %+v", att)
	}
}

func TestActorFailedAttachBecomesDirtyThenRetriesClean(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	first := true
	port := &fakePort{
		attachFn: func(req AttachRequest) AttachResult {
			if first {
				first = false
				return AttachResult{BootID: req.BootID, Generation: req.Generation, Dirty: true, DirtyReason: "old request"}
			}
			return AttachResult{
				BootID: req.BootID, Generation: req.Generation, Token: req.Token,
				SlotID: req.Slot.ID, ObservedOffset: req.Offset,
			}
		},
	}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "retried attach", func() bool {
		tr, _ := actor.Transport()
		a, d := port.counts()
		return tr.Phase == TransportAttached && a == 2 && d == 1
	})
	if d := port.detachRequests(); d[0].Reason != "clean" {
		t.Fatalf("dirty source was not cleaned: %+v", d)
	}
}

func TestActorLeavesDuringAttachThenDetaches(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 0})
	release := make(chan struct{})
	port := &fakePort{
		attachFn: func(req AttachRequest) AttachResult {
			<-release
			return AttachResult{
				BootID: req.BootID, Generation: req.Generation, Token: req.Token,
				SlotID: req.Slot.ID, ObservedOffset: req.Offset,
			}
		},
	}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attach dispatched", func() bool {
		a, _ := port.counts()
		return a == 1
	})
	if err := actor.Listen(false); err != nil {
		t.Fatal(err)
	}
	if err := actor.Reconcile(); err != nil {
		t.Fatal(err)
	}
	// The attach is still in flight; no second operation may be dispatched.
	if _, d := port.counts(); d != 0 {
		t.Fatalf("detach raced in-flight attach: %+v", port.detachRequests())
	}
	close(release)
	waitFor(t, "detached after late attach", func() bool {
		tr, _ := actor.Transport()
		a, d := port.counts()
		return a == 1 && d == 1 && tr.Phase == TransportParked
	})
}

func TestActorRejectsMismatchedAttachToken(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	attempts := 0
	port := &fakePort{
		attachFn: func(req AttachRequest) AttachResult {
			attempts++
			if attempts == 1 {
				return AttachResult{
					BootID: req.BootID, Generation: req.Generation, Token: "wrong-token",
					SlotID: req.Slot.ID, ObservedOffset: req.Offset,
				}
			}
			return AttachResult{
				BootID: req.BootID, Generation: req.Generation, Token: req.Token,
				SlotID: req.Slot.ID, ObservedOffset: req.Offset,
			}
		},
	}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "second valid attach", func() bool {
		tr, _ := actor.Transport()
		a, d := port.counts()
		return tr.Phase == TransportAttached && a == 2 && d == 1
	})
	port.mu.Lock()
	firstToken := port.attaches[0].Token
	secondToken := port.attaches[1].Token
	port.mu.Unlock()
	if firstToken == secondToken {
		t.Fatalf("retry reused token %q", firstToken)
	}
	if tr, _ := actor.Transport(); tr.ActiveToken != secondToken {
		t.Fatalf("active token = %q, want %q", tr.ActiveToken, secondToken)
	}
}

func TestActorAdoptsMatchingLiveSourceWithoutCut(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	if _, err := m.CommitSlot(testSlot("s1", "t1", OriginPicker), clk.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartAiring("s1", clk.Now(), true, false); err != nil {
		t.Fatal(err)
	}
	m.ObserveTransport(TransportAttached, "boot-1", "existing-token", "s1", clk.Now())
	m.SetListening(true, clk.Now())
	port := &fakePort{}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if a, d := port.counts(); a != 0 || d != 0 {
		t.Fatalf("restart cut matching live source: attach=%d detach=%d", a, d)
	}
	tr, _ := actor.Transport()
	if tr.Phase != TransportAttached || tr.ActiveToken != "existing-token" {
		t.Fatalf("transport after restart = %+v", tr)
	}
}

func TestActorEnqueuesNextAndAdoptsObservedTransition(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached
	})
	if err := actor.CommitSlot(testSlot("s2", "t2", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "next request enqueued", func() bool {
		return len(port.enqueueRequests()) == 1
	})
	enq := port.enqueueRequests()[0]
	if enq.Slot.ID != "s2" || enq.Token == "" || enq.Generation == 0 {
		t.Fatalf("enqueue request = %+v", enq)
	}
	port.mu.Lock()
	port.observeFn = func() (TransportObservation, error) {
		return TransportObservation{
			BootID: "boot-1", Generation: enq.Generation, Token: port.attaches[0].Token,
			SlotID: "s1", ObservedToken: enq.Token, ObservedSlot: "s2",
			Current: true,
		}, nil
	}
	port.mu.Unlock()
	clk.Add(30 * time.Second)
	if err := actor.Observe(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "observed transition to s2", func() bool {
		snap, _ := actor.Snapshot()
		return snap.Current != nil && snap.Current.ID == "s2"
	})
	snap, _ := actor.Snapshot()
	if len(snap.Airings) != 2 {
		t.Fatalf("airings = %+v", snap.Airings)
	}
	if snap.Airings[0].SlotID != "s1" || snap.Airings[0].EndReason != EndTransitioned || !snap.Airings[0].EndedAt.Equal(clk.Now()) {
		t.Fatalf("previous airing = %+v", snap.Airings[0])
	}
	if snap.Airings[1].SlotID != "s2" || !snap.Airings[1].Observed || !snap.Airings[1].Active() {
		t.Fatalf("next airing = %+v", snap.Airings[1])
	}
	if tr, _ := actor.Transport(); tr.ActiveSlot != "s2" || tr.ActiveToken != enq.Token {
		t.Fatalf("transport after transition = %+v", tr)
	}
	if snaps, _ := actor.Snapshot(); len(snaps.Queued) != 0 {
		t.Fatalf("dispatched slot stayed queued: %+v", snaps.Queued)
	}
}

func TestActorReattachesWhenCurrentSlotChanges(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first attach", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached
	})
	if err := actor.CommitSlot(testSlot("s2", "t2", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s2", false, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reattached to new slot", func() bool {
		tr, _ := actor.Transport()
		a, d := port.counts()
		return tr.Phase == TransportAttached && tr.ActiveSlot == "s2" && a == 2 && d == 1
	})
}

func TestActorReattachReenqueuesDispatchedNext(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second, Codecs: []string{"mp3"}})
	port := &fakePort{}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached
	})
	if err := actor.CommitSlot(testSlot("s2", "t2", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first enqueue", func() bool { return len(port.enqueueRequests()) == 1 })
	first := port.enqueueRequests()[0]
	if err := actor.Listen(false); err != nil {
		t.Fatal(err)
	}
	clk.Add(91 * time.Second)
	if err := actor.Reconcile(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "detached", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportParked
	})
	snap, _ := actor.Snapshot()
	if len(snap.Queued) != 1 || snap.Queued[0].Status != SlotCommitted {
		t.Fatalf("queued after detach = %+v", snap.Queued)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Reconcile(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reattached", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached
	})
	waitFor(t, "second enqueue", func() bool { return len(port.enqueueRequests()) == 2 })
	second := port.enqueueRequests()[1]
	if second.Slot.ID != "s2" || second.Token == first.Token || second.Generation <= first.Generation {
		t.Fatalf("reattach enqueue = %+v, first = %+v", second, first)
	}
	waitFor(t, "next dispatched", func() bool {
		snap, _ := actor.Snapshot()
		return len(snap.Queued) == 1 && snap.Queued[0].Status == SlotDispatched
	})
	attach := port.attachRequests()[len(port.attachRequests())-1]
	port.mu.Lock()
	port.observeFn = func() (TransportObservation, error) {
		return TransportObservation{
			BootID: "boot-1", Generation: second.Generation, Token: attach.Token,
			SlotID: "s1", ObservedToken: second.Token, ObservedSlot: "s2", Current: true,
		}, nil
	}
	port.mu.Unlock()
	clk.Add(5 * time.Second)
	if err := actor.Observe(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "observed next after reattach", func() bool {
		snap, _ := actor.Snapshot()
		return snap.Current != nil && snap.Current.ID == "s2"
	})
}

func TestActorObserveDetectsMixerRestartAndRecovers(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second, Codecs: []string{"mp3"}})
	port := &fakePort{}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached to boot-1", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached && tr.BootID == "boot-1"
	})
	port.mu.Lock()
	port.observeFn = func() (TransportObservation, error) {
		return TransportObservation{BootID: "boot-2", Token: ""}, nil
	}
	port.mu.Unlock()
	if err := actor.Observe(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reattached to boot-2", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached && tr.BootID == "boot-2"
	})
	if len(port.detachRequests()) != 1 || port.detachRequests()[0].BootID != "boot-2" {
		t.Fatalf("detach requests after restart = %+v", port.detachRequests())
	}
	attaches := port.attachRequests()
	if len(attaches) != 2 || attaches[1].BootID != "boot-2" {
		t.Fatalf("attach requests after restart = %+v", attaches)
	}
}

func TestActorDetachFailureUsesBackoffNotHotLoop(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 0})
	port := &fakePort{
		detachFn: func(req DetachRequest) DetachResult {
			return DetachResult{BootID: req.BootID, Generation: req.Generation, Err: "mixer down", DirtyReason: "mixer down"}
		},
	}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached
	})
	if err := actor.Listen(false); err != nil {
		t.Fatal(err)
	}
	if err := actor.Reconcile(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first failed detach", func() bool { return len(port.detachRequests()) >= 1 })
	time.Sleep(150 * time.Millisecond)
	if got := len(port.detachRequests()); got > 2 {
		t.Fatalf("detach failure hot loop: %d requests", got)
	}
}

func TestActorRejectsCancelWhileEnqueueInFlight(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	release := make(chan struct{})
	port := &fakePort{}
	port.enqueueFn = func(EnqueueRequest) error {
		<-release
		return nil
	}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached
	})
	if err := actor.CommitSlot(testSlot("s2", "t2", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "enqueue started", func() bool { return len(port.enqueueRequests()) == 1 })
	if err := actor.CancelNext(); !errors.Is(err, ErrTransportBusy) {
		t.Fatalf("cancel during enqueue = %v, want busy", err)
	}
	close(release)
	waitFor(t, "next dispatched", func() bool {
		snap, _ := actor.Snapshot()
		return len(snap.Queued) == 1 && snap.Queued[0].Status == SlotDispatched
	})
	if err := actor.CancelNext(); err != nil {
		t.Fatalf("cancel dispatched: %v", err)
	}
	waitFor(t, "clear waiting sent", func() bool { return len(port.clearRequests()) == 1 })
	if got := port.clearRequests()[0]; got.SlotID != "s2" {
		t.Fatalf("clear waiting target = %+v", got)
	}
	waitFor(t, "slot cancelled", func() bool {
		snap, _ := actor.Snapshot()
		return len(snap.Queued) == 0
	})
}

func TestActorEnqueueRetryReusesIdempotentToken(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	attempts := 0
	var mu sync.Mutex
	port := &fakePort{
		enqueueFn: func(EnqueueRequest) error {
			mu.Lock()
			defer mu.Unlock()
			attempts++
			if attempts == 1 {
				return errors.New("timeout after execute")
			}
			return nil
		},
	}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached
	})
	if err := actor.CommitSlot(testSlot("s2", "t2", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first enqueue attempt", func() bool { return len(port.enqueueRequests()) == 1 })
	time.Sleep(1100 * time.Millisecond)
	if err := actor.Reconcile(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "retry enqueue", func() bool { return len(port.enqueueRequests()) >= 2 })
	reqs := port.enqueueRequests()
	if reqs[0].Generation != reqs[1].Generation || reqs[0].Token != reqs[1].Token ||
		reqs[0].OperationID != reqs[1].OperationID {
		t.Fatalf("retry was not idempotent: first=%+v second=%+v", reqs[0], reqs[1])
	}
}

func TestActorRejectsAttachCompletionForExpiredTarget(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	release := make(chan struct{})
	port := &fakePort{}
	port.attachFn = func(req AttachRequest) AttachResult {
		<-release
		return AttachResult{BootID: req.BootID, Generation: req.Generation, Token: req.Token, SlotID: req.Slot.ID}
	}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.CommitSlot(testSlot("s2", "t2", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attach in flight", func() bool { return len(port.attachRequests()) == 1 })
	if err := actor.SkipCurrent(); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s2", false, true); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitFor(t, "reattached to current slot s2", func() bool {
		tr, _ := actor.Transport()
		att := port.attachRequests()
		return tr.Phase == TransportAttached && tr.ActiveSlot == "s2" && len(att) >= 2 && att[len(att)-1].Slot.ID == "s2"
	})
	if len(port.detachRequests()) == 0 {
		t.Fatal("stale attach completion was not rejected with a clean detach")
	}
}

func TestActorClearWaitingAlreadyCurrentObservesTransitionInsteadOfCancelling(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached
	})
	if err := actor.CommitSlot(testSlot("s2", "t2", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "next dispatched", func() bool {
		snap, _ := actor.Snapshot()
		return len(snap.Queued) == 1 && snap.Queued[0].Status == SlotDispatched
	})
	enq := port.enqueueRequests()[0]
	attach := port.attachRequests()[0]
	port.mu.Lock()
	port.observeFn = func() (TransportObservation, error) {
		return TransportObservation{
			BootID: "boot-1", Generation: enq.Generation, Token: attach.Token,
			SlotID: "s1", ObservedToken: enq.Token, ObservedSlot: "s2", Current: true,
		}, nil
	}
	port.mu.Unlock()
	port.clearFn = func(ClearWaitingRequest) error { return ErrTargetAlreadyCurrent }
	if err := actor.CancelNext(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "natural transition observed after already_current", func() bool {
		snap, _ := actor.Snapshot()
		return snap.Current != nil && snap.Current.ID == "s2"
	})
	snap, _ := actor.Snapshot()
	if len(snap.Queued) != 0 {
		t.Fatalf("promoted slot stayed queued: %+v", snap.Queued)
	}
	if snap.Airings[len(snap.Airings)-1].SlotID != "s2" {
		t.Fatalf("promoted slot airing missing: %+v", snap.Airings)
	}
}

func TestActorAttachesDemandedCodecAndStartsAdditionalMountsWithoutReset(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second, Codecs: []string{"mp3", "opus"}})
	port := &fakePort{}
	actor := NewActor(m, port, "boot-1", clk.Now)
	defer actor.Close()
	if err := actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := actor.StartAiring("s1", false, true); err != nil {
		t.Fatal(err)
	}
	if err := actor.AddCodecDemand("opus", 1); err != nil {
		t.Fatal(err)
	}
	if err := actor.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached opus", func() bool {
		tr, _ := actor.Transport()
		return tr.Phase == TransportAttached
	})
	attaches := port.attachRequests()
	if len(attaches) != 1 || len(attaches[0].Codecs) != 1 || attaches[0].Codecs[0] != "opus" {
		t.Fatalf("attach codecs = %+v, want only opus", attaches)
	}
	if err := actor.AddCodecDemand("mp3", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "mp3 mount started", func() bool { return len(port.mountRequests()) == 1 })
	mount := port.mountRequests()[0]
	if !mount.Start || mount.Codec != "mp3" {
		t.Fatalf("mount request = %+v, want start mp3", mount)
	}
	if len(port.attachRequests()) != 1 {
		t.Fatalf("adding a codec reset the source: attaches=%d", len(port.attachRequests()))
	}
	if err := actor.AddCodecDemand("opus", -1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "opus mount stopped", func() bool { return len(port.mountRequests()) == 2 })
	stop := port.mountRequests()[1]
	if stop.Start || stop.Codec != "opus" {
		t.Fatalf("mount request = %+v, want stop opus", stop)
	}
	if len(port.attachRequests()) != 1 || len(port.detachRequests()) != 0 {
		t.Fatalf("mount change reset source: attach=%d detach=%d", len(port.attachRequests()), len(port.detachRequests()))
	}
}

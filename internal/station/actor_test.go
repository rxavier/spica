package station

import (
	"context"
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
	mu       sync.Mutex
	attaches []AttachRequest
	detaches []DetachRequest
	attachFn func(AttachRequest) AttachResult
	detachFn func(DetachRequest) DetachResult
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

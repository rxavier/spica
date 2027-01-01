package station

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type queueSelector struct {
	mu         sync.Mutex
	tracks     []string
	durations  []time.Duration
	calls      []SelectionInput
	failPicker bool
}

func (s *queueSelector) Select(_ context.Context, in SelectionInput) (Slot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, in)
	if in.Plan.Effective == AuthorityPicker && s.failPicker {
		s.failPicker = false
		return Slot{}, errors.New("ranker unavailable")
	}
	if len(s.tracks) == 0 {
		return Slot{}, errors.New("no tracks")
	}
	track := s.tracks[0]
	s.tracks = s.tracks[1:]
	dur := 100 * time.Second
	if len(s.durations) > 0 {
		dur = s.durations[0]
		s.durations = s.durations[1:]
	}
	return Slot{
		TrackID: track,
		URI:     "http://example/" + track,
		Reason:  "Test",
		Cue:     CueSnapshot{EffectiveDuration: dur},
	}, nil
}

func (s *queueSelector) callSnapshot() []SelectionInput {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]SelectionInput(nil), s.calls...)
}

func TestRuntimeMaterialisesAndAdvancesDetachedTimeline(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second, Codecs: []string{"mp3"}})
	port := &fakePort{}
	sel := &queueSelector{tracks: []string{"t1", "t2", "t3", "t4"}}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()

	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	snap, _ := rt.Snapshot()
	if snap.Current == nil || snap.Current.TrackID != "t1" || len(snap.Queued) != 1 || snap.Queued[0].TrackID != "t2" {
		t.Fatalf("after first tick: current=%+v queued=%+v", snap.Current, snap.Queued)
	}
	if len(snap.Airings) != 1 || !snap.Airings[0].OffAir || snap.Airings[0].Observed {
		t.Fatalf("initial airing = %+v", snap.Airings)
	}
	if a, _ := port.counts(); a != 0 {
		t.Fatalf("detached runtime attached %d times", a)
	}

	clk.Add(101 * time.Second)
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	snap, _ = rt.Snapshot()
	if snap.Current == nil || snap.Current.TrackID != "t2" || len(snap.Queued) != 1 || snap.Queued[0].TrackID != "t3" {
		t.Fatalf("after advance: current=%+v queued=%+v", snap.Current, snap.Queued)
	}
	if len(snap.Airings) != 2 || !snap.Airings[1].Active() || !snap.Airings[1].OffAir {
		t.Fatalf("airings after advance = %+v", snap.Airings)
	}
	wantEnd := baseTime().Add(100 * time.Second)
	if !snap.Airings[0].EndedAt.Equal(wantEnd) || snap.Airings[0].EndReason != EndTransitioned {
		t.Fatalf("previous airing end = %+v, want %s", snap.Airings[0], wantEnd)
	}
	if calls := sel.callSnapshot(); len(calls) != 3 {
		t.Fatalf("selector calls = %d, want 3", len(calls))
	}
}

func TestRuntimeAttachesOnListenAndActorEnqueuesNext(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	sel := &queueSelector{tracks: []string{"t1", "t2", "t3"}}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()

	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached on listen", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == TransportAttached
	})
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "queued next enqueued", func() bool {
		return len(port.enqueueRequests()) == 1
	})
	enq := port.enqueueRequests()[0]
	if enq.Slot.TrackID != "t2" {
		t.Fatalf("enqueued slot = %+v", enq.Slot)
	}
	snap, _ := rt.Snapshot()
	if snap.Current == nil || snap.Current.TrackID != "t1" || !snap.Airings[0].Heard {
		t.Fatalf("attached state = %+v airings=%+v", snap.Current, snap.Airings)
	}
}

func TestRuntimeDetachesAfterGraceAndKeepsProjectedTimeline(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	sel := &queueSelector{tracks: []string{"t1", "t2", "t3"}}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()

	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == TransportAttached
	})
	if err := rt.Listen(false); err != nil {
		t.Fatal(err)
	}
	clk.Add(91 * time.Second)
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "detached after grace", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == TransportParked
	})
	snap, _ := rt.Snapshot()
	if snap.Current == nil || snap.Current.TrackID != "t1" {
		t.Fatalf("timeline did not stay on current slot during detach: %+v", snap.Current)
	}
	if !snap.Airings[0].EndedAt.IsZero() {
		// 91s < 100s duration, so the airing is still active.
		t.Fatalf("airing ended before duration: %+v", snap.Airings[0])
	}
}

type recordingEvents struct {
	committed []SlotID
	started   []SlotID
	heard     []SlotID
	skipped   []SlotID
}

func (e *recordingEvents) SlotCommitted(slot Slot)         { e.committed = append(e.committed, slot.ID) }
func (e *recordingEvents) SlotStarted(slot Slot, _ Airing) { e.started = append(e.started, slot.ID) }
func (e *recordingEvents) SlotHeard(slot Slot, _ Airing)   { e.heard = append(e.heard, slot.ID) }
func (e *recordingEvents) SlotSkipped(slot Slot, _ Airing) { e.skipped = append(e.skipped, slot.ID) }

func TestRuntimeEventsFireOnce(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	sel := &queueSelector{tracks: []string{"t1", "t2", "t3"}}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()
	events := &recordingEvents{}
	rt.SetEvents(events)
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	if len(events.committed) != 2 || len(events.started) != 1 || events.started[0] == "" {
		t.Fatalf("events after first tick: %+v", events)
	}
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	if len(events.started) != 1 || len(events.heard) != 0 {
		t.Fatalf("duplicate events after second tick: %+v", events)
	}
	if err := rt.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == TransportAttached
	})
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	if len(events.heard) != 1 || len(events.started) != 1 {
		t.Fatalf("heard events = %+v", events)
	}
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	if len(events.heard) != 1 {
		t.Fatalf("heard emitted twice: %+v", events)
	}
}

func TestRuntimeSkipDetachedMarksSkippedAndPromotesNext(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	sel := &queueSelector{tracks: []string{"t1", "t2", "t3"}}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()
	events := &recordingEvents{}
	rt.SetEvents(events)
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	clk.Add(10 * time.Second)
	res, err := rt.Skip()
	if err != nil {
		t.Fatal(err)
	}
	if res.TrackID != "t2" || !res.Cut || !res.Queued {
		t.Fatalf("skip result = %+v", res)
	}
	snap, _ := rt.Snapshot()
	if snap.Current == nil || snap.Current.TrackID != "t2" {
		t.Fatalf("current after detached skip = %+v", snap.Current)
	}
	if len(snap.Airings) != 2 || !snap.Airings[0].Skipped || snap.Airings[0].EndReason != EndSkipped {
		t.Fatalf("skipped airing = %+v", snap.Airings)
	}
	if len(events.skipped) != 1 || len(events.started) != 2 {
		t.Fatalf("events after skip = %+v", events)
	}
}

func TestRuntimeSkipAttachedCutsAndAdoptsObservedNext(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	sel := &queueSelector{tracks: []string{"t1", "t2", "t3"}}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == TransportAttached
	})
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "next enqueued", func() bool {
		return len(port.enqueueRequests()) == 1
	})
	enq := port.enqueueRequests()[0]
	res, err := rt.Skip()
	if err != nil {
		t.Fatal(err)
	}
	if res.TrackID != "t2" || !res.Cut || !res.Queued {
		t.Fatalf("skip result = %+v", res)
	}
	waitFor(t, "skip sent", func() bool { return len(port.skipRequests()) == 1 })
	port.mu.Lock()
	port.observeFn = func() (TransportObservation, error) {
		return TransportObservation{
			BootID: "boot-1", Generation: enq.Generation, Token: port.attachRequests()[0].Token,
			SlotID: "s-1", ObservedToken: enq.Token, ObservedSlot: "s-2", Current: true,
		}, nil
	}
	port.mu.Unlock()
	clk.Add(10 * time.Second)
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "observed skip transition", func() bool {
		snap, _ := rt.Snapshot()
		return snap.Current != nil && snap.Current.TrackID == "t2"
	})
	snap, _ := rt.Snapshot()
	if len(snap.Airings) != 2 || !snap.Airings[0].Skipped || !snap.Airings[1].Active() {
		t.Fatalf("airings after attached skip = %+v", snap.Airings)
	}
}

func TestRuntimeReplaceNextCancelsQueuedAndReselects(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	sel := &queueSelector{tracks: []string{"t1", "t2", "t3", "t4"}}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	snap, _ := rt.Snapshot()
	if len(snap.Queued) != 1 || snap.Queued[0].TrackID != "t2" {
		t.Fatalf("initial queued = %+v", snap.Queued)
	}
	clk.Add(5 * time.Second)
	if err := rt.ReplaceNext(); err != nil {
		t.Fatal(err)
	}
	snap, _ = rt.Snapshot()
	if snap.Current == nil || snap.Current.TrackID != "t1" {
		t.Fatalf("current changed on replace: %+v", snap.Current)
	}
	if len(snap.Queued) != 1 || snap.Queued[0].TrackID != "t3" {
		t.Fatalf("queued after replace = %+v", snap.Queued)
	}
	// The cancelled selection must not stay in picker soft history, while the
	// current slot and replacement stay.
	picks := snap.PickerSelections()
	if len(picks) != 2 || picks[0].TrackID != "t1" || picks[1].TrackID != "t3" {
		t.Fatalf("picker selections after cancel = %+v", picks)
	}
}

func TestRuntimePickerFailureFallsBackToRotation(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	sel := &queueSelector{tracks: []string{"t1", "t2", "t3"}, failPicker: true}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()

	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	snap, _ := rt.Snapshot()
	if snap.Current == nil || snap.Current.Origin != OriginRotation || snap.Current.DegradedReason != "picker_failed" {
		t.Fatalf("current after picker failure = %+v", snap.Current)
	}
	if len(snap.Airings) != 1 || snap.Airings[0].Origin != OriginRotation {
		t.Fatalf("airings after picker failure = %+v", snap.Airings)
	}
	calls := sel.callSnapshot()
	if len(calls) < 2 || calls[0].Plan.Effective != AuthorityPicker ||
		calls[1].Plan.Effective != AuthorityRotation || calls[1].Plan.DegradedReason != "picker_failed" {
		t.Fatalf("selector calls = %+v", calls)
	}
}

type effectsSelector struct {
	mu       sync.Mutex
	tracks   []string
	commits  []SlotID
	refunds  []SlotID
	failNext bool
	calls    int
}

func (s *effectsSelector) Select(_ context.Context, in SelectionInput) (Slot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.failNext && in.Plan.Effective == AuthorityPicker {
		s.failNext = false
		return Slot{}, errors.New("picker unavailable")
	}
	if len(s.tracks) == 0 {
		return Slot{}, errors.New("no tracks")
	}
	id := s.tracks[0]
	s.tracks = s.tracks[1:]
	return Slot{TrackID: id, URI: "http://example/" + id, Cue: CueSnapshot{EffectiveDuration: 30 * time.Second}}, nil
}

func (s *effectsSelector) CommitSelection(slot Slot) error {
	s.mu.Lock()
	s.commits = append(s.commits, slot.ID)
	s.mu.Unlock()
	return nil
}

func (s *effectsSelector) RefundSelection(slot Slot) error {
	s.mu.Lock()
	s.refunds = append(s.refunds, slot.ID)
	s.mu.Unlock()
	return nil
}

func TestRuntimeReplaceNextRefundsDisplacedDirectiveAndDoesNotDoubleConsume(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	m.SetDirective(&Directive{Generation: 7, Kind: "energy", Direction: "up", ReferenceID: "ref", Remaining: 2})
	port := &fakePort{}
	sel := &effectsSelector{tracks: []string{"t1", "t2", "t3"}}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	diag, _ := rt.Diagnostics()
	if diag.Directive == nil || diag.Directive.Remaining != 0 {
		t.Fatalf("directive after initial picks = %+v", diag.Directive)
	}
	if err := rt.ReplaceNext(); err != nil {
		t.Fatal(err)
	}
	diag, _ = rt.Diagnostics()
	if diag.Directive == nil || diag.Directive.Remaining != 0 {
		t.Fatalf("directive after replace = %+v", diag.Directive)
	}
	if len(sel.commits) != 3 || len(sel.refunds) != 1 {
		t.Fatalf("effects commits=%v refunds=%v", sel.commits, sel.refunds)
	}
	snap, _ := rt.Snapshot()
	if len(snap.PickerSelections()) != 2 {
		t.Fatalf("active selections = %+v", snap.PickerSelections())
	}
}

func TestRuntimeReplaceNextWithConsumesFinalDirectiveStep(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	sel := &effectsSelector{tracks: []string{"t1", "t2"}}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()
	if err := rt.actor.CommitSlot(testSlot("s1", "t1", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	if err := rt.actor.StartAiringAt("s1", clk.Now(), false, true); err != nil {
		t.Fatal(err)
	}
	if err := rt.actor.SetDirective(&Directive{Generation: 9, Kind: "style", ReferenceID: "ref", Remaining: 1}); err != nil {
		t.Fatal(err)
	}
	if err := rt.actor.CommitSlot(testSlot("s2", "t2", OriginPicker)); err != nil {
		t.Fatal(err)
	}
	forced := testSlot("s3", "t3", OriginDirective)
	forced.DirectiveGeneration = 9
	if err := rt.ReplaceNextWith(forced); err != nil {
		t.Fatalf("replace with final directive step: %v", err)
	}
	snap, _ := rt.Snapshot()
	if len(snap.Queued) != 1 || snap.Queued[0].TrackID != "t3" || snap.Queued[0].Origin != OriginDirective {
		t.Fatalf("queued after forced directive pick = %+v", snap.Queued)
	}
	diag, _ := rt.Diagnostics()
	if diag.Directive == nil || diag.Directive.Remaining != 0 {
		t.Fatalf("directive after forced final step = %+v", diag.Directive)
	}
}

func TestRuntimePickerHealthRecoversAfterSuccessfulRetry(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	sel := &queueSelector{tracks: []string{"t1", "t2", "t3", "t4"}, failPicker: true}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	diag, _ := rt.Diagnostics()
	if diag.PickerHealth.OK {
		t.Fatalf("picker should be degraded after first failure: %+v", diag.PickerHealth)
	}
	clk.Add(31 * time.Second)
	if err := rt.ReplaceNext(); err != nil {
		t.Fatal(err)
	}
	diag, _ = rt.Diagnostics()
	if !diag.PickerHealth.OK || diag.PickerHealth.LastError != "" {
		t.Fatalf("picker health did not recover: %+v", diag.PickerHealth)
	}
}

func TestRuntimeZeroDurationSelectorSlotAdvancesDetached(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{}
	sel := &queueSelector{tracks: []string{"t1", "t2", "t3"}, durations: []time.Duration{0, 30 * time.Second, 30 * time.Second}}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	snap, _ := rt.Snapshot()
	if snap.Current == nil || snap.Current.Cue.EffectiveDuration <= 0 {
		t.Fatalf("zero duration slot did not receive fallback: %+v", snap.Current)
	}
	clk.Add(200 * time.Second)
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	snap, _ = rt.Snapshot()
	if snap.Current == nil || snap.Current.TrackID != "t2" {
		t.Fatalf("detached timeline did not advance past zero-duration slot: %+v", snap.Current)
	}
}

func TestRuntimeAttachedSkipFailureReportsNotCut(t *testing.T) {
	clk := &fakeClock{t: baseTime()}
	m := NewMachine("s", Policy{PickOffAir: true, IdleGrace: 90 * time.Second})
	port := &fakePort{skipFn: func(SkipRequest) error { return errors.New("mixer skip failed") }}
	sel := &queueSelector{tracks: []string{"t1", "t2", "t3"}}
	rt := NewRuntime(m, port, "boot-1", sel, clk.Now)
	defer rt.Close()
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Listen(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "attached", func() bool {
		tr, _ := rt.Transport()
		return tr.Phase == TransportAttached
	})
	if err := rt.Tick(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "next dispatched", func() bool {
		snap, _ := rt.Snapshot()
		return len(snap.Queued) == 1 && snap.Queued[0].Status == SlotDispatched
	})
	res, err := rt.Skip()
	if err != nil {
		t.Fatal(err)
	}
	if res.Cut {
		t.Fatalf("failed mixer skip reported cut: %+v", res)
	}
	snap, _ := rt.Snapshot()
	if snap.Current == nil || snap.Current.TrackID != "t1" {
		t.Fatalf("current changed after failed skip: %+v", snap.Current)
	}
	if len(snap.Airings) == 0 || snap.Airings[0].Skipped {
		t.Fatalf("failed skip marked old airing skipped: %+v", snap.Airings)
	}
}

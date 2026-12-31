package station

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrActorStopped reports a command sent to a stopped actor.
var ErrActorStopped = errors.New("station actor stopped")

// AttachRequest is one idempotent transport intent to attach the station source
// and demanded mounts to a slot at an offset.
type AttachRequest struct {
	OperationID OperationID
	Token       string
	Generation  uint64
	BootID      string
	Slot        Slot
	Offset      time.Duration
	Codecs      []string
}

// AttachResult is the transport observation for an attach operation.
type AttachResult struct {
	BootID         string
	Generation     uint64
	Token          string
	SlotID         SlotID
	ObservedOffset time.Duration
	Dirty          bool
	DirtyReason    string
	Err            string
}

// DetachRequest is one idempotent transport intent to stop encoders and clear
// or reset the source.
type DetachRequest struct {
	OperationID OperationID
	Generation  uint64
	BootID      string
	Reason      string
}

// DetachResult reports whether the source is confirmed clean and parked.
type DetachResult struct {
	BootID      string
	Generation  uint64
	Clean       bool
	DirtyReason string
	Err         string
}

// TransportPort executes transport intents. Implementations must be safe for
// concurrent use; the actor keeps at most one operation in flight per station.
type TransportPort interface {
	Attach(context.Context, AttachRequest) AttachResult
	Detach(context.Context, DetachRequest) DetachResult
}

// EnqueueRequest is an idempotent next-slot dispatch to an attached source.
type EnqueueRequest struct {
	OperationID OperationID
	Token       string
	Generation  uint64
	BootID      string
	Slot        Slot
}

// EnqueuePort is implemented by transports that can append the next request
// without resetting the active source.
type EnqueuePort interface {
	Enqueue(context.Context, EnqueueRequest) error
}

// SkipPort is implemented by transports that can cut the current source track.
type SkipPort interface {
	Skip(context.Context, SkipRequest) error
}

// SkipRequest is a generation-gated source cut.
type SkipRequest struct {
	OperationID OperationID
	Generation  uint64
	BootID      string
}

// TransportObservation is a readback of source state and observed metadata.
type TransportObservation struct {
	BootID        string
	Generation    uint64
	Token         string
	SlotID        SlotID
	ObservedToken string
	ObservedSlot  SlotID
	LastLine      string
	QueueLen      int
	Current       bool
	Elapsed       time.Duration
}

// ClearWaitingRequest clears waiting requests without touching the current
// source track.
type ClearWaitingRequest struct {
	OperationID OperationID
	Generation  uint64
	BootID      string
}

// ClearWaitingPort clears the transport waiting queue.
type ClearWaitingPort interface {
	ClearWaiting(context.Context, ClearWaitingRequest) error
}

// ObservePort reports the current source observation.
type ObservePort interface {
	Observe(context.Context) (TransportObservation, error)
}

type command struct {
	fn    func(*Machine) error
	reply chan error
}

type completion struct {
	opID       OperationID
	attach     *AttachResult
	detach     *DetachResult
	enqueue    *enqueueCompletion
	observe    *observeCompletion
	skip       *skipCompletion
	cancelNext *cancelNextCompletion
}

type skipCompletion struct {
	opID   OperationID
	from   SlotID
	target SlotID
	err    error
}

type enqueueCompletion struct {
	opID   OperationID
	slotID SlotID
	token  string
	err    error
}

type observeCompletion struct {
	obs TransportObservation
	err error
}

type cancelNextCompletion struct {
	opID   OperationID
	slotID SlotID
	err    error
}

type pendingOperation struct {
	opID       OperationID
	kind       string
	generation uint64
	token      string
	slotID     SlotID
}

// Actor serializes all station mutations and reconciles desired transport
// against observed transport. External port calls run in workers and return
// generation-tagged completions.
type Actor struct {
	m    *Machine
	port TransportPort
	now  func() time.Time

	bootID           string
	generation       uint64
	nextOp           uint64
	pending          *pendingOperation
	observing        bool
	observeRequested bool
	enqueueBlocked   bool
	enqueued         map[SlotID]string
	skipFrom         SlotID

	commands    chan command
	completions chan completion
	done        chan struct{}
	closeOnce   sync.Once
	wg          sync.WaitGroup
}

// NewActor creates and starts a station actor. port may be nil for pure
// state-machine tests that never attach.
func NewActor(m *Machine, port TransportPort, bootID string, now func() time.Time) *Actor {
	if now == nil {
		now = time.Now
	}
	a := &Actor{
		m:           m,
		port:        port,
		now:         now,
		bootID:      bootID,
		commands:    make(chan command),
		completions: make(chan completion, 16),
		done:        make(chan struct{}),
		enqueued:    make(map[SlotID]string),
	}
	a.wg.Add(1)
	go a.loop()
	return a
}

// Close stops the actor loop.
func (a *Actor) Close() {
	a.closeOnce.Do(func() {
		close(a.done)
		a.wg.Wait()
	})
}

func (a *Actor) loop() {
	defer a.wg.Done()
	for {
		select {
		case <-a.done:
			return
		case cmd := <-a.commands:
			err := cmd.fn(a.m)
			a.reconcile()
			cmd.reply <- err
		case comp := <-a.completions:
			if comp.observe != nil {
				a.finishObserve(comp)
			} else {
				a.finish(comp)
			}
			a.reconcile()
		}
	}
}

func (a *Actor) call(fn func(*Machine) error) error {
	reply := make(chan error, 1)
	select {
	case a.commands <- command{fn: fn, reply: reply}:
	case <-a.done:
		return ErrActorStopped
	}
	select {
	case err := <-reply:
		return err
	case <-a.done:
		return ErrActorStopped
	}
}

// Reconcile asks the actor to compare desired and observed transport now. It is
// useful after advancing an injected clock in tests.
func (a *Actor) Reconcile() error {
	return a.call(func(*Machine) error { return nil })
}

// Observe asks the actor to poll the transport readback and adopt any observed
// next-slot transition. It also clears any enqueue retry block.
func (a *Actor) Observe() error {
	return a.call(func(*Machine) error {
		a.observeRequested = true
		a.enqueueBlocked = false
		return nil
	})
}

// ProductState returns the four-state product summary at the actor clock.
func (a *Actor) ProductState() (ProductState, error) {
	var out ProductState
	err := a.call(func(m *Machine) error {
		out = m.ProductState(a.now())
		return nil
	})
	return out, err
}

// Diagnostics returns a copy of the runtime-visible station state.
func (a *Actor) Diagnostics() (Diagnostics, error) {
	var out Diagnostics
	err := a.call(func(m *Machine) error {
		now := a.now()
		out.Product = m.ProductState(now)
		out.Plan = m.SelectionPlan(now)
		out.Transport = m.Transport()
		snap := m.Snapshot()
		out.Current = snap.Current
		out.Queued = snap.Queued
		out.Directive = m.Directive()
		out.PickerHealth = m.PickerHealth()
		return nil
	})
	return out, err
}

// Transport returns a copy of the observed transport state.
func (a *Actor) Transport() (Transport, error) {
	var out Transport
	err := a.call(func(m *Machine) error {
		out = m.Transport()
		return nil
	})
	return out, err
}

// Slot returns a copy of one slot.
func (a *Actor) Slot(id SlotID) (*Slot, bool, error) {
	var (
		out *Slot
		ok  bool
	)
	err := a.call(func(m *Machine) error {
		if slot, found := m.Slot(id); found {
			copySlot := *slot
			out, ok = &copySlot, true
		}
		return nil
	})
	return out, ok, err
}

// Snapshot returns a copy of the projection snapshot.
func (a *Actor) Snapshot() (Snapshot, error) {
	var out Snapshot
	err := a.call(func(m *Machine) error {
		out = m.Snapshot()
		return nil
	})
	return out, err
}

// SelectionPlan returns the resolved selector for the next unpicked slot.
func (a *Actor) SelectionPlan() (SelectionPlan, error) {
	var out SelectionPlan
	err := a.call(func(m *Machine) error {
		out = m.SelectionPlan(a.now())
		return nil
	})
	return out, err
}

// NewSlotID allocates the next slot identifier from the station machine.
func (a *Actor) NewSlotID(prefix string) (SlotID, error) {
	var out SlotID
	err := a.call(func(m *Machine) error {
		out = m.NextSlotID(prefix)
		return nil
	})
	return out, err
}

// Listen updates effective listening demand at the actor clock.
func (a *Actor) Listen(active bool) error {
	return a.call(func(m *Machine) error {
		m.SetListening(active, a.now())
		return nil
	})
}

// Hold sets or clears an explicit operator attachment hold.
func (a *Actor) Hold(active bool) error {
	return a.call(func(m *Machine) error {
		m.SetHold(active, a.now())
		return nil
	})
}

// SetPolicy updates future-slot policy.
func (a *Actor) SetPolicy(p Policy) error {
	return a.call(func(m *Machine) error {
		m.SetPolicy(p)
		return nil
	})
}

// SetDirective replaces or clears the operator directive.
func (a *Actor) SetDirective(d *Directive) error {
	return a.call(func(m *Machine) error {
		m.SetDirective(d)
		return nil
	})
}

// RecordPickerFailure records picker degradation.
func (a *Actor) RecordPickerFailure(err string, retryAfter time.Duration) error {
	return a.call(func(m *Machine) error {
		m.RecordPickerFailure(err, a.now(), retryAfter)
		return nil
	})
}

// RecordPickerSuccess clears picker degradation.
func (a *Actor) RecordPickerSuccess() error {
	return a.call(func(m *Machine) error {
		m.RecordPickerSuccess()
		return nil
	})
}

// CommitSlot commits a slot, recording picker/directive history.
func (a *Actor) CommitSlot(slot Slot) error {
	return a.call(func(m *Machine) error {
		_, err := m.CommitSlot(slot, a.now())
		return err
	})
}

// StartAiring makes a slot current and records a logical airing at the actor
// clock.
func (a *Actor) StartAiring(id SlotID, observed, offAir bool) error {
	return a.StartAiringAt(id, a.now(), observed, offAir)
}

// StartAiringAt makes a slot current at an explicit boundary time.
func (a *Actor) StartAiringAt(id SlotID, at time.Time, observed, offAir bool) error {
	return a.call(func(m *Machine) error {
		_, err := m.StartAiring(id, at, observed, offAir)
		return err
	})
}

// SkipCurrent marks the current airing skipped.
func (a *Actor) SkipCurrent() error {
	return a.call(func(m *Machine) error {
		_, err := m.SkipCurrent(a.now())
		return err
	})
}

// CancelSlot cancels a slot that has not started.
func (a *Actor) CancelSlot(id SlotID) error {
	return a.call(func(m *Machine) error {
		return m.CancelSlot(id)
	})
}

// CancelNext cancels the next queued slot, clearing its waiting transport
// request first when it has already been dispatched.
func (a *Actor) CancelNext() error {
	return a.call(func(m *Machine) error {
		var target *Slot
		for _, q := range m.QueuedSlots() {
			copySlot := q
			if copySlot.Status == SlotCommitted || copySlot.Status == SlotDispatched {
				target = &copySlot
				break
			}
		}
		if target == nil {
			return errors.New("no queued slot to cancel")
		}
		if target.Status == SlotCommitted {
			return m.CancelSlot(target.ID)
		}
		port, ok := a.port.(ClearWaitingPort)
		if !ok {
			return errors.New("transport does not support clearing waiting requests")
		}
		if a.pending != nil {
			return errors.New("transport operation already in flight")
		}
		a.generation++
		req := ClearWaitingRequest{
			OperationID: a.nextOperationID("clear_waiting"),
			Generation:  a.generation,
			BootID:      a.bootID,
		}
		slotID := target.ID
		a.pending = &pendingOperation{opID: req.OperationID, kind: "clear_waiting", generation: req.Generation, slotID: slotID}
		go func() {
			cerr := port.ClearWaiting(context.Background(), req)
			select {
			case a.completions <- completion{
				opID:       req.OperationID,
				cancelNext: &cancelNextCompletion{opID: req.OperationID, slotID: slotID, err: cerr},
			}:
			case <-a.done:
			}
		}()
		return nil
	})
}

// SkipNext sends a generation-gated source cut to the active transport. The
// target is the first dispatched queued slot; its observed token completes the
// transition and marks the previous airing skipped.
func (a *Actor) SkipNext() error {
	var callErr error
	err := a.call(func(m *Machine) error {
		port, ok := a.port.(SkipPort)
		if !ok {
			return errors.New("transport does not support skip")
		}
		if a.pending != nil {
			return errors.New("transport operation already in flight")
		}
		cur := m.CurrentSlot()
		if cur == nil {
			return ErrNoCurrent
		}
		var target *Slot
		for _, q := range m.QueuedSlots() {
			copySlot := q
			if copySlot.Status == SlotDispatched {
				target = &copySlot
				break
			}
		}
		if target == nil {
			return errors.New("next slot is not dispatched")
		}
		a.generation++
		req := SkipRequest{
			OperationID: a.nextOperationID("skip"),
			Generation:  a.generation,
			BootID:      a.bootID,
		}
		from := cur.ID
		a.pending = &pendingOperation{
			opID:       req.OperationID,
			kind:       "skip",
			generation: req.Generation,
			slotID:     target.ID,
		}
		go func() {
			serr := port.Skip(context.Background(), req)
			select {
			case a.completions <- completion{
				opID: req.OperationID,
				skip: &skipCompletion{opID: req.OperationID, from: from, target: target.ID, err: serr},
			}:
			case <-a.done:
			}
		}()
		return nil
	})
	if err != nil {
		return err
	}
	return callErr
}

// EndAiring ends a slot airing with a reason.
func (a *Actor) EndAiring(id SlotID, reason EndReason, skipped bool) error {
	return a.call(func(m *Machine) error {
		return m.EndAiring(id, a.now(), reason, skipped)
	})
}

func (a *Actor) nextOperationID(kind string) OperationID {
	a.nextOp++
	return OperationID(fmt.Sprintf("%s-%d", kind, a.nextOp))
}

func (a *Actor) reconcile() {
	if a.port == nil {
		return
	}
	if a.pending == nil && a.observeRequested {
		if observer, ok := a.port.(ObservePort); ok && !a.observing && a.m.Transport().Phase == TransportAttached {
			a.observeRequested = false
			a.observing = true
			go func() {
				obs, err := observer.Observe(context.Background())
				select {
				case a.completions <- completion{observe: &observeCompletion{obs: obs, err: err}}:
				case <-a.done:
				}
			}()
		}
	}
	if a.pending != nil {
		return
	}
	at := a.now()
	desired := a.m.DesiredAttached(at)
	tr := a.m.Transport()
	if desired {
		switch tr.Phase {
		case TransportAttached:
			cur := a.m.CurrentSlot()
			if cur == nil || tr.ActiveSlot != cur.ID {
				a.dispatchDetach("target_changed")
				return
			}
			a.enqueueNext()
		case TransportParked:
			a.dispatchAttach(at)
		case TransportDirty, TransportUnknown:
			a.dispatchDetach("clean")
		case TransportAttaching:
			a.dispatchDetach("orphaned attach")
		}
		return
	}
	switch tr.Phase {
	case TransportAttached, TransportAttaching:
		a.dispatchDetach("no demand")
	case TransportDirty, TransportUnknown:
		a.dispatchDetach("clean")
	case TransportDetaching:
		// Already handled by pending operation.
	}
}

func (a *Actor) enqueueNext() {
	if a.enqueueBlocked {
		return
	}
	port, ok := a.port.(EnqueuePort)
	if !ok {
		return
	}
	var next *Slot
	for _, q := range a.m.QueuedSlots() {
		copySlot := q
		if copySlot.Status == SlotCommitted {
			next = &copySlot
			break
		}
	}
	if next == nil {
		return
	}
	a.generation++
	req := EnqueueRequest{
		OperationID: a.nextOperationID("enqueue"),
		Token:       fmt.Sprintf("%s:next:%d", next.ID, a.generation),
		Generation:  a.generation,
		BootID:      a.bootID,
		Slot:        *next,
	}
	a.pending = &pendingOperation{
		opID:       req.OperationID,
		kind:       "enqueue",
		generation: req.Generation,
		token:      req.Token,
		slotID:     req.Slot.ID,
	}
	go func() {
		err := port.Enqueue(context.Background(), req)
		select {
		case a.completions <- completion{
			opID:    req.OperationID,
			enqueue: &enqueueCompletion{opID: req.OperationID, slotID: req.Slot.ID, token: req.Token, err: err},
		}:
		case <-a.done:
		}
	}()
}

func (a *Actor) finishObserve(comp completion) {
	a.observing = false
	if comp.observe == nil || comp.observe.err != nil {
		return
	}
	obs := comp.observe.obs
	tr := a.m.Transport()
	if tr.Phase != TransportAttached || obs.ObservedToken == "" || obs.ObservedSlot == "" {
		return
	}
	slotID, ok := slotForEnqueuedToken(a.enqueued, obs.ObservedSlot, obs.ObservedToken)
	if !ok {
		return
	}
	at := a.now()
	if a.skipFrom != "" {
		if cur := a.m.CurrentSlot(); cur != nil && cur.ID == a.skipFrom {
			_, _ = a.m.SkipCurrent(at)
		}
		a.skipFrom = ""
	}
	if _, err := a.m.StartAiring(slotID, at, true, false); err != nil {
		return
	}
	delete(a.enqueued, slotID)
	a.m.ObserveTransport(TransportAttached, obs.BootID, obs.ObservedToken, slotID, at)
	_ = a.m.MarkHeard(slotID, at, 0)
}

func slotForEnqueuedToken(tokens map[SlotID]string, slot SlotID, token string) (SlotID, bool) {
	for id, tok := range tokens {
		if id == slot && tok == token {
			return id, true
		}
	}
	return "", false
}

func (a *Actor) dispatchAttach(at time.Time) {
	slot := a.m.CurrentSlot()
	if slot == nil {
		return
	}
	offset := time.Duration(0)
	snap := a.m.Snapshot()
	for i := len(snap.Airings) - 1; i >= 0; i-- {
		if snap.Airings[i].SlotID != slot.ID {
			continue
		}
		if snap.Airings[i].StartedAt.After(at) {
			offset = 0
		} else {
			offset = at.Sub(snap.Airings[i].StartedAt)
		}
		break
	}
	if slot.Cue.EffectiveDuration > 0 && offset >= slot.Cue.EffectiveDuration {
		return
	}
	a.generation++
	req := AttachRequest{
		OperationID: a.nextOperationID("attach"),
		Token:       fmt.Sprintf("%s:%d", slot.ID, a.generation),
		Generation:  a.generation,
		BootID:      a.bootID,
		Slot:        *slot,
		Offset:      offset,
		Codecs:      a.m.TransportCodecs(),
	}
	op := &pendingOperation{
		opID:       req.OperationID,
		kind:       "attach",
		generation: req.Generation,
		token:      req.Token,
		slotID:     req.Slot.ID,
	}
	a.pending = op
	a.m.ObserveTransport(TransportAttaching, a.bootID, "", slot.ID, at)
	go func() {
		res := a.port.Attach(context.Background(), req)
		select {
		case a.completions <- completion{opID: req.OperationID, attach: &res}:
		case <-a.done:
		}
	}()
}

func (a *Actor) dispatchDetach(reason string) {
	at := a.now()
	a.generation++
	req := DetachRequest{
		OperationID: a.nextOperationID("detach"),
		Generation:  a.generation,
		BootID:      a.bootID,
		Reason:      reason,
	}
	a.pending = &pendingOperation{
		opID:       req.OperationID,
		kind:       "detach",
		generation: req.Generation,
	}
	a.m.ObserveTransport(TransportDetaching, a.bootID, "", "", at)
	go func() {
		res := a.port.Detach(context.Background(), req)
		select {
		case a.completions <- completion{opID: req.OperationID, detach: &res}:
		case <-a.done:
		}
	}()
}

func (a *Actor) finish(comp completion) {
	if a.pending == nil || comp.opID != a.pending.opID {
		return
	}
	pending := a.pending
	a.pending = nil
	at := a.now()
	if comp.cancelNext != nil {
		if comp.cancelNext.err != nil {
			a.m.SetSourceError(comp.cancelNext.err.Error())
			return
		}
		delete(a.enqueued, comp.cancelNext.slotID)
		if err := a.m.CancelSlot(comp.cancelNext.slotID); err != nil {
			a.m.SetSourceError(err.Error())
		}
		return
	}
	if comp.skip != nil {
		if comp.skip.err != nil {
			a.m.SetSourceError(comp.skip.err.Error())
			return
		}
		if cur := a.m.CurrentSlot(); cur != nil && cur.ID == comp.skip.from {
			a.skipFrom = comp.skip.from
		} else {
			_ = a.m.MarkAiringSkipped(comp.skip.from, at)
		}
		return
	}
	if comp.enqueue != nil {
		if comp.enqueue.err != nil {
			a.enqueueBlocked = true
			a.m.SetSourceError(comp.enqueue.err.Error())
			return
		}
		if err := a.m.DispatchSlot(comp.enqueue.slotID); err != nil {
			a.m.SetSourceError(err.Error())
			return
		}
		a.enqueued[comp.enqueue.slotID] = comp.enqueue.token
		return
	}
	if comp.attach != nil {
		res := comp.attach
		if res.Err != "" || res.Dirty || res.BootID == "" ||
			res.Generation != pending.generation || res.Token != pending.token ||
			res.SlotID != pending.slotID {
			reason := res.Err
			if reason == "" {
				reason = res.DirtyReason
			}
			if reason == "" {
				reason = "attach verification mismatch"
			}
			a.m.ObserveTransport(TransportDirty, a.bootID, "", "", at)
			a.m.SetSourceDirty(reason)
			a.m.SetSourceError(reason)
			return
		}
		a.bootID = res.BootID
		a.m.ObserveTransport(TransportAttached, res.BootID, res.Token, res.SlotID, at)
		a.m.ClearSourceDirty()
		a.m.ClearSourceError()
		if cur := a.m.CurrentSlot(); cur != nil && cur.ID == res.SlotID {
			_ = a.m.MarkHeard(res.SlotID, at, res.ObservedOffset)
		}
		return
	}
	if comp.detach != nil {
		res := comp.detach
		if res.Err != "" || !res.Clean || res.DirtyReason != "" ||
			res.BootID == "" || res.Generation != pending.generation {
			reason := res.Err
			if reason == "" {
				reason = res.DirtyReason
			}
			if reason == "" {
				reason = "detach verification mismatch"
			}
			a.m.ObserveTransport(TransportDirty, a.bootID, "", "", at)
			a.m.SetSourceDirty(reason)
			a.m.SetSourceError(reason)
			return
		}
		a.bootID = res.BootID
		a.m.ObserveTransport(TransportParked, a.bootID, "", "", at)
		a.m.ClearSourceDirty()
		a.m.ClearSourceError()
	}
}

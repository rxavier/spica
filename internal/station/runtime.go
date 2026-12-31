package station

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// SelectionInput is the state passed to a station selector when a slot is
// materialised.
type SelectionInput struct {
	StationID string
	Plan      SelectionPlan
	Snapshot  Snapshot
	At        time.Time
}

// Selector chooses one slot using the supplied plan and timeline snapshot.
type Selector interface {
	Select(context.Context, SelectionInput) (Slot, error)
}

// RuntimeEvents receives timeline events for compatibility adapters and
// diagnostics. Callbacks run on the runtime caller goroutine.
type RuntimeEvents interface {
	SlotCommitted(Slot)
	SlotStarted(Slot, Airing)
	SlotHeard(Slot, Airing)
	SlotSkipped(Slot, Airing)
}

// Runtime drives one station actor's timeline: it materialises current and
// next slots, advances detached wall-clock boundaries, and leaves attached
// boundaries to observed transport transitions.
type Runtime struct {
	id          string
	actor       *Actor
	selector    Selector
	now         func() time.Time
	events      RuntimeEvents
	seen        map[SlotID]bool
	seenHeard   map[SlotID]bool
	seenSkipped map[SlotID]bool
	tickMu      sync.Mutex
}

// NewRuntime creates a station runtime around an actor and a selector.
func NewRuntime(m *Machine, port TransportPort, bootID string, selector Selector, now func() time.Time) *Runtime {
	if now == nil {
		now = time.Now
	}
	return &Runtime{
		id:          m.ID(),
		actor:       NewActor(m, port, bootID, now),
		selector:    selector,
		now:         now,
		seen:        make(map[SlotID]bool),
		seenHeard:   make(map[SlotID]bool),
		seenSkipped: make(map[SlotID]bool),
	}
}

// Diagnostics is the observable state of one station runtime.
type Diagnostics struct {
	Product      ProductState
	Plan         SelectionPlan
	Transport    Transport
	Current      *Slot
	Queued       []Slot
	Directive    *Directive
	PickerHealth PickerHealth
}

// Diagnostics returns the current runtime/product/transport state.
func (r *Runtime) Diagnostics() (Diagnostics, error) { return r.actor.Diagnostics() }

// SetEvents installs optional timeline event callbacks.
func (r *Runtime) SetEvents(events RuntimeEvents) { r.events = events }

// Close stops the runtime actor.
func (r *Runtime) Close() { r.actor.Close() }

func (r *Runtime) committed(slot Slot) {
	slot.Status = SlotCommitted
	if r.events != nil {
		r.events.SlotCommitted(slot)
	}
}

func (r *Runtime) emitAirings(snap Snapshot) {
	if r.events == nil {
		return
	}
	for _, airing := range snap.Airings {
		slot, ok, err := r.actor.Slot(airing.SlotID)
		if err != nil || !ok {
			continue
		}
		if !r.seen[airing.SlotID] {
			r.seen[airing.SlotID] = true
			r.events.SlotStarted(*slot, airing)
		}
		if airing.Heard && !r.seenHeard[airing.SlotID] {
			r.seenHeard[airing.SlotID] = true
			r.events.SlotHeard(*slot, airing)
		}
		if airing.Skipped && !r.seenSkipped[airing.SlotID] {
			r.seenSkipped[airing.SlotID] = true
			r.events.SlotSkipped(*slot, airing)
		}
	}
}

// Listen updates effective listener demand.
func (r *Runtime) Listen(active bool) error { return r.actor.Listen(active) }

// Hold sets or clears the operator attachment hold.
func (r *Runtime) Hold(active bool) error { return r.actor.Hold(active) }

// SetDirective synchronizes the persisted operator directive into the actor.
func (r *Runtime) SetDirective(d *Directive) error { return r.actor.SetDirective(d) }

// ErrNoCurrentSlot reports a skip with no current slot.
var ErrNoCurrentSlot = errors.New("no current slot")

// SkipResult describes the target selected by a skip.
type SkipResult struct {
	TrackID string
	Reason  string
	Queued  bool
	Cut     bool
}

// Skip marks the current airing skipped and moves to the committed next slot,
// or materialises one when the queue is empty. Attached sources cut through the
// transport skip operation and transition on observed metadata.
func (r *Runtime) Skip() (*SkipResult, error) {
	r.tickMu.Lock()
	defer r.tickMu.Unlock()
	if err := r.tickLocked(); err != nil {
		return nil, err
	}
	now := r.now()
	snap, err := r.actor.Snapshot()
	if err != nil {
		return nil, err
	}
	if snap.Current == nil {
		return nil, ErrNoCurrentSlot
	}
	if len(snap.Queued) == 0 {
		slot, err := r.selectSlot(now, snap)
		if err != nil {
			return nil, err
		}
		if err := r.actor.CommitSlot(slot); err != nil {
			return nil, err
		}
		r.committed(slot)
		snap, err = r.actor.Snapshot()
		if err != nil {
			return nil, err
		}
	}
	target := snap.Queued[0]
	res := &SkipResult{TrackID: target.TrackID, Reason: target.Reason}
	tr, err := r.actor.Transport()
	if err != nil {
		return nil, err
	}
	if tr.Phase == TransportAttached {
		// Wait for the actor to enqueue the committed target with its token.
		deadline := time.Now().Add(3 * time.Second)
		for {
			qsnap, err := r.actor.Snapshot()
			if err != nil {
				return nil, err
			}
			if len(qsnap.Queued) > 0 && qsnap.Queued[0].ID == target.ID && qsnap.Queued[0].Status == SlotDispatched {
				break
			}
			if time.Now().After(deadline) {
				return nil, errors.New("next slot was not dispatched before skip")
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err := r.actor.SkipNext(); err != nil {
			return nil, err
		}
		res.Queued = true
		res.Cut = true
		return res, nil
	}
	if err := r.actor.SkipCurrent(); err != nil {
		return nil, err
	}
	if err := r.actor.StartAiringAt(target.ID, now, false, true); err != nil {
		return nil, err
	}
	res.Cut = true
	snap, err = r.actor.Snapshot()
	if err == nil {
		r.emitAirings(snap)
	}
	return res, nil
}

// Transport returns the observed transport state.
func (r *Runtime) Transport() (Transport, error) { return r.actor.Transport() }

// Snapshot returns the projection snapshot.
func (r *Runtime) Snapshot() (Snapshot, error) { return r.actor.Snapshot() }

// ProductState returns the four-state product summary.
func (r *Runtime) ProductState() (ProductState, error) { return r.actor.ProductState() }

// Tick materialises the timeline head and next slot as needed, advances a
// detached station across its wall-clock boundary, and polls attached
// transport observations.
func (r *Runtime) Tick() error {
	r.tickMu.Lock()
	defer r.tickMu.Unlock()
	return r.tickLocked()
}

func (r *Runtime) tickLocked() error {
	if r.selector == nil {
		return fmt.Errorf("station runtime %s has no selector", r.id)
	}
	if err := r.actor.Reconcile(); err != nil {
		return err
	}
	if err := r.actor.Observe(); err != nil {
		return err
	}
	now := r.now()
	snap, err := r.actor.Snapshot()
	if err != nil {
		return err
	}
	tr, err := r.actor.Transport()
	if err != nil {
		return err
	}
	attached := tr.Phase == TransportAttached
	if snap.Current == nil {
		slot, err := r.selectSlot(now, snap)
		if err != nil {
			return err
		}
		if err := r.actor.CommitSlot(slot); err != nil {
			return err
		}
		r.committed(slot)
		if err := r.actor.StartAiringAt(slot.ID, now, false, !attached); err != nil {
			return err
		}
		snap, err = r.actor.Snapshot()
		if err != nil {
			return err
		}
	}
	cur := snap.Current
	if cur == nil {
		return nil
	}
	if !attached {
		if airing := activeAiringFor(snap, cur.ID); airing != nil && cur.Cue.EffectiveDuration > 0 {
			end := airing.StartedAt.Add(cur.Cue.EffectiveDuration)
			if !now.Before(end) {
				start := now
				if now.Sub(end) <= 5*time.Second {
					start = end
				}
				var next Slot
				if len(snap.Queued) > 0 {
					next = snap.Queued[0]
					// It is already committed; StartAiring promotes it.
				} else {
					selected, err := r.selectSlot(start, snap)
					if err != nil {
						return err
					}
					if err := r.actor.CommitSlot(selected); err != nil {
						return err
					}
					r.committed(selected)
					next = selected
				}
				if err := r.actor.StartAiringAt(next.ID, start, false, true); err != nil {
					return err
				}
				snap, err = r.actor.Snapshot()
				if err != nil {
					return err
				}
			}
		}
	}
	if len(snap.Queued) == 0 {
		slot, err := r.selectSlot(now, snap)
		if err != nil {
			return err
		}
		if err := r.actor.CommitSlot(slot); err != nil {
			return err
		}
		r.committed(slot)
	}
	if snap, err = r.actor.Snapshot(); err != nil {
		return err
	}
	r.emitAirings(snap)
	return nil
}

func (r *Runtime) cancelQueuedNextLocked(snap Snapshot) error {
	if len(snap.Queued) == 0 {
		return nil
	}
	target := snap.Queued[0]
	if target.Status == SlotCommitted {
		return r.actor.CancelSlot(target.ID)
	}
	if err := r.actor.CancelNext(); err != nil {
		return err
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		next, err := r.actor.Snapshot()
		if err != nil {
			return err
		}
		found := false
		for _, q := range next.Queued {
			if q.ID == target.ID {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("queued slot was not cancelled before timeout")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ReplaceNext cancels the queued next slot and selects a fresh next slot under
// the current policy/directive.
func (r *Runtime) ReplaceNext() error {
	r.tickMu.Lock()
	defer r.tickMu.Unlock()
	if err := r.tickLocked(); err != nil {
		return err
	}
	now := r.now()
	snap, err := r.actor.Snapshot()
	if err != nil {
		return err
	}
	if err := r.cancelQueuedNextLocked(snap); err != nil {
		return err
	}
	snap, err = r.actor.Snapshot()
	if err != nil {
		return err
	}
	slot, err := r.selectSlot(now, snap)
	if err != nil {
		return err
	}
	if err := r.actor.CommitSlot(slot); err != nil {
		return err
	}
	r.committed(slot)
	return nil
}

// ReplaceNextWith cancels the queued next slot and commits an explicit slot.
func (r *Runtime) ReplaceNextWith(slot Slot) error {
	r.tickMu.Lock()
	defer r.tickMu.Unlock()
	if err := r.tickLocked(); err != nil {
		return err
	}
	snap, err := r.actor.Snapshot()
	if err != nil {
		return err
	}
	if err := r.cancelQueuedNextLocked(snap); err != nil {
		return err
	}
	if slot.ID == "" {
		id, err := r.actor.NewSlotID("s")
		if err != nil {
			return err
		}
		slot.ID = id
	}
	if slot.PlannedStart.IsZero() {
		slot.PlannedStart = r.now()
	}
	if err := r.actor.CommitSlot(slot); err != nil {
		return err
	}
	r.committed(slot)
	return nil
}

func activeAiringFor(snap Snapshot, slotID SlotID) *Airing {
	for i := len(snap.Airings) - 1; i >= 0; i-- {
		if snap.Airings[i].SlotID == slotID && snap.Airings[i].Active() {
			copyAiring := snap.Airings[i]
			return &copyAiring
		}
	}
	return nil
}

func (r *Runtime) selectSlot(at time.Time, snap Snapshot) (Slot, error) {
	plan, err := r.actor.SelectionPlan()
	if err != nil {
		return Slot{}, err
	}
	input := SelectionInput{StationID: r.id, Plan: plan, Snapshot: snap, At: at}
	slot, err := r.selector.Select(context.Background(), input)
	if err != nil && plan.Authority == AuthorityPicker && plan.Effective == AuthorityPicker {
		_ = r.actor.RecordPickerFailure(err.Error(), 30*time.Second)
		plan, err = r.actor.SelectionPlan()
		if err != nil {
			return Slot{}, err
		}
		input.Plan = plan
		slot, err = r.selector.Select(context.Background(), input)
	}
	if err != nil {
		return Slot{}, err
	}
	if slot.ID == "" {
		id, err := r.actor.NewSlotID("s")
		if err != nil {
			return Slot{}, err
		}
		slot.ID = id
	}
	switch plan.Effective {
	case AuthorityPicker:
		if plan.DirectiveActive {
			slot.Origin = OriginDirective
			slot.DirectiveGeneration = plan.DirectiveGeneration
		} else {
			slot.Origin = OriginPicker
		}
	default:
		slot.Origin = OriginRotation
	}
	slot.DegradedReason = plan.DegradedReason
	if slot.PlannedStart.IsZero() {
		slot.PlannedStart = at
	}
	return slot, nil
}

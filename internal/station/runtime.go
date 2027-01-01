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
	StationID  string
	Plan       SelectionPlan
	Snapshot   Snapshot
	SkipSlotID SlotID
	At         time.Time
}

// Selector chooses one slot using the supplied plan and timeline snapshot.
type Selector interface {
	Select(context.Context, SelectionInput) (Slot, error)
}

// SelectionEffects persists selector side effects. CommitSelection runs only
// after the slot commit succeeds; RefundSelection compensates a committed
// selection that is displaced before it starts.
type SelectionEffects interface {
	CommitSelection(Slot) error
	RefundSelection(Slot) error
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
	Demand       Demand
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

// SetGeneration seeds the actor's mixer generation cursor after startup
// adoption.
func (r *Runtime) SetGeneration(gen uint64) error { return r.actor.SetGeneration(gen) }

// SuppressExistingEvents marks already-started airings as emitted so restart
// adoption does not append duplicate now/history records.
func (r *Runtime) SuppressExistingEvents() {
	snap, err := r.Snapshot()
	if err != nil {
		return
	}
	for _, a := range snap.Airings {
		r.seen[a.SlotID] = true
		if a.Heard {
			r.seenHeard[a.SlotID] = true
		}
		if a.Skipped {
			r.seenSkipped[a.SlotID] = true
		}
	}
}

func (r *Runtime) committed(slot Slot) {
	slot.Status = SlotCommitted
	if r.events != nil {
		r.events.SlotCommitted(slot)
	}
}

func (r *Runtime) commitSelected(slot Slot) error {
	if err := r.actor.CommitSlot(slot); err != nil {
		return err
	}
	r.committed(slot)
	if slot.DirectiveUnusable {
		_ = r.actor.SetDirective(nil)
	}
	if effects, ok := r.selector.(SelectionEffects); ok {
		if err := effects.CommitSelection(slot); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) refundSelection(slot Slot) error {
	if effects, ok := r.selector.(SelectionEffects); ok {
		return effects.RefundSelection(slot)
	}
	return nil
}

func (r *Runtime) emitAirings(snap Snapshot) {
	if r.events == nil {
		return
	}
	for _, airing := range snap.Airings {
		needStarted := !r.seen[airing.SlotID]
		needHeard := airing.Heard && !r.seenHeard[airing.SlotID]
		needSkipped := airing.Skipped && !r.seenSkipped[airing.SlotID]
		if !needStarted && !needHeard && !needSkipped {
			continue
		}
		slot, ok, err := r.actor.Slot(airing.SlotID)
		if err != nil || !ok {
			continue
		}
		if needStarted {
			r.seen[airing.SlotID] = true
			r.events.SlotStarted(*slot, airing)
		}
		if needHeard {
			r.seenHeard[airing.SlotID] = true
			r.events.SlotHeard(*slot, airing)
		}
		if needSkipped {
			r.seenSkipped[airing.SlotID] = true
			r.events.SlotSkipped(*slot, airing)
		}
	}
}

// Listen updates effective listener demand.
func (r *Runtime) Listen(active bool) error { return r.actor.Listen(active) }

// Hold sets or clears the operator attachment hold.
func (r *Runtime) Hold(active bool) error { return r.actor.Hold(active) }

// HoldTimed sets a time-limited attachment hold.
func (r *Runtime) HoldTimed(reason string, duration time.Duration) error {
	return r.actor.HoldTimed(reason, duration)
}

// HoldTimedCodec sets a time-limited attachment hold for an optional codec.
func (r *Runtime) HoldTimedCodec(reason, codec string, duration time.Duration) error {
	return r.actor.HoldTimedCodec(reason, codec, duration)
}

// AddCodecDemand adjusts an encoder demand hint.
func (r *Runtime) AddCodecDemand(codec string, delta int) error {
	return r.actor.AddCodecDemand(codec, delta)
}

// SetDirective synchronizes the persisted operator directive into the actor.
func (r *Runtime) SetDirective(d *Directive) error { return r.actor.SetDirective(d) }

// SetPolicy updates policy for future materialised slots.
func (r *Runtime) SetPolicy(p Policy) error { return r.actor.SetPolicy(p) }

// ErrNoCurrentSlot reports a skip with no current slot.
var ErrNoCurrentSlot = errors.New("no current slot")

// SkipResult describes the target selected by a skip.
type SkipResult struct {
	TrackID        string
	Reason         string
	SkippedTrackID string
	Queued         bool
	Cut            bool
}

// Skip marks the current airing skipped and moves to the committed next slot,
// or materialises one when the queue is empty. Attached sources cut through the
// transport skip operation and transition on observed metadata.
func (r *Runtime) Skip() (*SkipResult, error) {
	r.tickMu.Lock()
	defer r.tickMu.Unlock()
	if err := r.actor.Reconcile(); err != nil {
		return nil, err
	}
	if err := r.actor.Observe(); err != nil {
		return nil, err
	}
	now := r.now()
	snap, err := r.actor.Snapshot()
	if err != nil {
		return nil, err
	}
	if snap.Current == nil {
		if err := r.tickLocked(); err != nil {
			return nil, err
		}
		snap, err = r.actor.Snapshot()
		if err != nil {
			return nil, err
		}
	}
	if snap.Current == nil {
		return nil, ErrNoCurrentSlot
	}
	cur := snap.Current
	hadQueued := len(snap.Queued) > 0
	var target Slot
	if hadQueued {
		target = snap.Queued[0]
	} else {
		slot, err := r.selectSlotWithSkip(now, snap, cur.ID)
		if err != nil {
			return nil, err
		}
		if err := r.commitSelected(slot); err != nil {
			return nil, err
		}
		snap, err = r.actor.Snapshot()
		if err != nil {
			return nil, err
		}
		if len(snap.Queued) == 0 {
			return nil, errors.New("skip target was not committed")
		}
		target = snap.Queued[0]
	}
	res := &SkipResult{
		TrackID:        target.TrackID,
		Reason:         target.Reason,
		SkippedTrackID: cur.TrackID,
		Queued:         hadQueued,
	}
	tr, err := r.actor.Transport()
	if err != nil {
		return nil, err
	}
	if tr.Phase == TransportAttached {
		deadline := time.Now().Add(3 * time.Second)
		for {
			qsnap, err := r.actor.Snapshot()
			if err != nil {
				return nil, err
			}
			found := false
			for _, q := range qsnap.Queued {
				if q.ID == target.ID {
					found = true
					if q.Status == SlotDispatched {
						goto dispatched
					}
					break
				}
			}
			if !found {
				return nil, errors.New("skip target left the queue before dispatch")
			}
			if time.Now().After(deadline) {
				return nil, errors.New("next slot was not dispatched before skip")
			}
			_ = r.actor.Reconcile()
			time.Sleep(20 * time.Millisecond)
		}
	dispatched:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		errSkip := r.actor.SkipNext(ctx)
		cancel()
		if errSkip != nil {
			res.Cut = false
			return res, nil
		}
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
		if err := r.commitSelected(slot); err != nil {
			return err
		}
		if err := r.actor.StartAiringAt(slot.ID, now, false, !attached); err != nil {
			return err
		}
		snap, err = r.actor.Snapshot()
		if err != nil {
			return err
		}
		r.emitAirings(snap)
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
				} else {
					selected, err := r.selectSlot(start, snap)
					if err != nil {
						return err
					}
					if err := r.commitSelected(selected); err != nil {
						return err
					}
					next = selected
				}
				if err := r.actor.StartAiringAt(next.ID, start, false, true); err != nil {
					return err
				}
				snap, err = r.actor.Snapshot()
				if err != nil {
					return err
				}
				r.emitAirings(snap)
			}
		}
	}
	if snap, err = r.actor.Snapshot(); err != nil {
		return err
	}
	if len(snap.Queued) == 0 {
		slot, err := r.selectSlot(now, snap)
		if err != nil {
			return err
		}
		if err := r.commitSelected(slot); err != nil {
			return err
		}
	}
	if snap, err = r.actor.Snapshot(); err != nil {
		return err
	}
	r.emitAirings(snap)
	return nil
}

func (r *Runtime) cancelQueuedNextLocked() error {
	deadline := time.Now().Add(5 * time.Second)
	var cancelling *Slot
	for {
		if err := r.actor.Observe(); err != nil {
			return err
		}
		snap, err := r.actor.Snapshot()
		if err != nil {
			return err
		}
		if cancelling != nil {
			if snap.Current != nil && snap.Current.ID == cancelling.ID {
				cancelling = nil
			} else {
				found := false
				for _, q := range snap.Queued {
					if q.ID == cancelling.ID {
						found = true
						break
					}
				}
				if !found {
					if err := r.refundSelection(*cancelling); err != nil {
						return err
					}
					cancelling = nil
					return nil
				}
			}
		}
		if len(snap.Queued) == 0 {
			return nil
		}
		target := snap.Queued[0]
		switch target.Status {
		case SlotCommitted:
			if err := r.actor.CancelSlot(target.ID); err != nil {
				if errors.Is(err, ErrTransportBusy) {
					if time.Now().After(deadline) {
						return errors.New("queued slot remained busy before timeout")
					}
					time.Sleep(15 * time.Millisecond)
					continue
				}
				return err
			}
			if err := r.refundSelection(target); err != nil {
				return err
			}
			return nil
		case SlotDispatched:
			copyTarget := target
			cancelling = &copyTarget
			if err := r.actor.CancelNext(); err != nil {
				if errors.Is(err, ErrTransportBusy) || errors.Is(err, ErrTargetAlreadyCurrent) {
					if time.Now().After(deadline) {
						return errors.New("queued slot was not cancelled before timeout")
					}
					time.Sleep(15 * time.Millisecond)
					continue
				}
				return err
			}
		default:
			return fmt.Errorf("queued slot %s is %s", target.ID, target.Status)
		}
		if time.Now().After(deadline) {
			return errors.New("queued slot was not cancelled before timeout")
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// ReplaceNext cancels the queued next slot and selects a fresh next slot under
// the current policy/directive.
func (r *Runtime) ReplaceNext() error {
	r.tickMu.Lock()
	defer r.tickMu.Unlock()
	snap, err := r.actor.Snapshot()
	if err != nil {
		return err
	}
	if snap.Current == nil {
		if err := r.tickLocked(); err != nil {
			return err
		}
	}
	if err := r.cancelQueuedNextLocked(); err != nil {
		return err
	}
	snap, err = r.actor.Snapshot()
	if err != nil {
		return err
	}
	now := r.now()
	slot, err := r.selectSlot(now, snap)
	if err != nil {
		return err
	}
	return r.commitSelected(slot)
}

// ReplaceNextWith cancels the queued next slot and commits an explicit slot.
func (r *Runtime) ReplaceNextWith(slot Slot) error {
	r.tickMu.Lock()
	defer r.tickMu.Unlock()
	snap, err := r.actor.Snapshot()
	if err != nil {
		return err
	}
	if snap.Current == nil {
		if err := r.tickLocked(); err != nil {
			return err
		}
	}
	if err := r.cancelQueuedNextLocked(); err != nil {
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
	if slot.Cue.EffectiveDuration <= 0 {
		slot.Cue.EffectiveDuration = 180 * time.Second
	}
	return r.commitSelected(slot)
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
	return r.selectSlotWithSkip(at, snap, "")
}

func (r *Runtime) selectSlotWithSkip(at time.Time, snap Snapshot, skipID SlotID) (Slot, error) {
	if skipID != "" {
		snap = snapshotMarkingSkipped(snap, skipID)
	}
	plan, err := r.actor.SelectionPlan()
	if err != nil {
		return Slot{}, err
	}
	input := SelectionInput{StationID: r.id, Plan: plan, Snapshot: snap, SkipSlotID: skipID, At: at}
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
	if plan.Effective == AuthorityPicker {
		_ = r.actor.RecordPickerSuccess()
	}
	if slot.ID == "" {
		id, err := r.actor.NewSlotID("s")
		if err != nil {
			return Slot{}, err
		}
		slot.ID = id
	}
	if slot.Origin == "" {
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
	}
	if slot.DirectiveUnusable {
		slot.Origin = OriginPicker
		slot.DirectiveGeneration = 0
	}
	slot.DegradedReason = plan.DegradedReason
	if slot.PlannedStart.IsZero() {
		slot.PlannedStart = at
	}
	if slot.Cue.EffectiveDuration <= 0 {
		slot.Cue.EffectiveDuration = 180 * time.Second
	}
	return slot, nil
}

func snapshotMarkingSkipped(snap Snapshot, slotID SlotID) Snapshot {
	airings := append([]Airing(nil), snap.Airings...)
	for i := range airings {
		if airings[i].SlotID == slotID {
			airings[i].Skipped = true
		}
	}
	snap.Airings = airings
	return snap
}

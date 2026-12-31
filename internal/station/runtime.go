package station

import (
	"context"
	"fmt"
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

// Runtime drives one station actor's timeline: it materialises current and
// next slots, advances detached wall-clock boundaries, and leaves attached
// boundaries to observed transport transitions.
type Runtime struct {
	id       string
	actor    *Actor
	selector Selector
	now      func() time.Time
}

// NewRuntime creates a station runtime around an actor and a selector.
func NewRuntime(m *Machine, port TransportPort, bootID string, selector Selector, now func() time.Time) *Runtime {
	if now == nil {
		now = time.Now
	}
	return &Runtime{
		id:       m.ID(),
		actor:    NewActor(m, port, bootID, now),
		selector: selector,
		now:      now,
	}
}

// Close stops the runtime actor.
func (r *Runtime) Close() { r.actor.Close() }

// Listen updates effective listener demand.
func (r *Runtime) Listen(active bool) error { return r.actor.Listen(active) }

// Hold sets or clears the operator attachment hold.
func (r *Runtime) Hold(active bool) error { return r.actor.Hold(active) }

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
	}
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

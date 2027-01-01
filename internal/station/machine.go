package station

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ErrSlotNotFound reports an unknown slot id.
var ErrSlotNotFound = errors.New("slot not found")

// ErrNoCurrent reports an operation that requires an active slot.
var ErrNoCurrent = errors.New("no current slot")

// Machine is the pure per-station state machine. All mutations are serialized
// by the caller (the station actor); external I/O and transport commands live
// outside this package.
type Machine struct {
	id        string
	policy    Policy
	demand    Demand
	transport Transport
	picker    PickerHealth
	directive *Directive

	slots      map[SlotID]*Slot
	queue      []SlotID
	selections []Selection
	airings    []Airing
	current    SlotID
	nextSeq    uint64

	codecDemand map[string]int
}

// NewMachine returns a station with no slots, idle demand and a healthy picker.
func NewMachine(id string, policy Policy) *Machine {
	if policy.IdleGrace < 0 {
		policy.IdleGrace = 0
	}
	return &Machine{
		id:        id,
		policy:    policy,
		transport: Transport{Phase: TransportParked},
		picker:    PickerHealth{OK: true},
		slots:     make(map[SlotID]*Slot),
	}
}

// ID returns the station id.
func (m *Machine) ID() string { return m.id }

// Policy returns a copy of the resolved station policy.
func (m *Machine) Policy() Policy { return m.policy }

// SetPolicy changes policy for future materialised slots. The current slot and
// already-materialised cues are untouched.
func (m *Machine) SetPolicy(p Policy) {
	if p.IdleGrace < 0 {
		p.IdleGrace = 0
	}
	m.policy = p
}

// TransportCodecs returns all configured mount codecs.
func (m *Machine) TransportCodecs() []string {
	return append([]string(nil), m.policy.Codecs...)
}

// AddCodecDemand records an encoder demand hint for one codec. Negative delta
// releases a previously requested listener/hold.
func (m *Machine) AddCodecDemand(codec string, delta int) {
	if codec == "" || delta == 0 {
		return
	}
	if m.codecDemand == nil {
		m.codecDemand = make(map[string]int)
	}
	m.codecDemand[codec] += delta
	if m.codecDemand[codec] <= 0 {
		delete(m.codecDemand, codec)
	}
}

// DesiredCodecs returns the explicitly demanded codecs and whether any demand
// hint exists. When specified is false callers should keep the station's full
// configured codec set (or leave an attached mount set unchanged).
func (m *Machine) DesiredCodecs() ([]string, bool) {
	seen := map[string]bool{}
	out := make([]string, 0, len(m.policy.Codecs))
	add := func(codec string) {
		if codec == "" || seen[codec] {
			return
		}
		seen[codec] = true
		out = append(out, codec)
	}
	holdCodec := ""
	if m.demand.Hold {
		holdCodec = m.demand.HoldCodec
	}
	for _, codec := range m.policy.Codecs {
		if codec == holdCodec || m.codecDemand[codec] > 0 {
			add(codec)
		}
	}
	add(holdCodec)
	if len(out) > 0 {
		return out, true
	}
	return append([]string(nil), m.policy.Codecs...), false
}

// Demand returns a copy of the current demand state.
func (m *Machine) Demand() Demand { return m.demand.Clone() }

// SetListening updates effective listener demand. A fresh listening session
// cancels any pending idle grace; the last listener leaving starts the grace
// lease unless an operator hold is active.
func (m *Machine) SetListening(active bool, at time.Time) {
	if active {
		if m.demand.HoldTimed {
			m.demand.Hold = false
			m.demand.HoldTimed = false
			m.demand.HoldReason = ""
			m.demand.HoldCodec = ""
			m.demand.HoldUntil = time.Time{}
		}
		m.demand.Listening = true
		m.demand.Since = at
		m.demand.GraceTill = time.Time{}
		return
	}
	if !m.demand.Listening {
		return
	}
	m.demand.Listening = false
	m.demand.Since = at
	if !m.demand.Hold {
		m.demand.GraceTill = at.Add(m.policy.IdleGrace)
	}
}

// SetHold sets or clears an explicit operator start hold. A hold keeps the
// desired transport attached without pretending somebody is listening.
func (m *Machine) SetHold(active bool, at time.Time) {
	was := m.demand.Hold
	m.demand.Hold = active
	m.demand.HoldTimed = false
	m.demand.HoldReason = ""
	m.demand.HoldCodec = ""
	m.demand.HoldUntil = time.Time{}
	m.demand.Since = at
	if active {
		m.demand.GraceTill = time.Time{}
		return
	}
	if was && !m.demand.Listening {
		m.demand.GraceTill = at.Add(m.policy.IdleGrace)
	}
}

// SetHoldTimed sets a time-limited attachment hold (for example a warm start).
// It is cleared by real listener demand or when it expires.
func (m *Machine) SetHoldTimed(reason string, at, until time.Time) {
	m.SetHoldTimedCodec(reason, "", at, until)
}

// SetHoldTimedCodec sets a timed hold optionally tied to one codec.
func (m *Machine) SetHoldTimedCodec(reason, codec string, at, until time.Time) {
	m.demand.Hold = true
	m.demand.HoldTimed = true
	m.demand.HoldReason = reason
	m.demand.HoldCodec = codec
	m.demand.HoldUntil = until
	m.demand.Since = at
	m.demand.GraceTill = time.Time{}
}

// ExpireHold clears a timed hold once its deadline passes.
func (m *Machine) ExpireHold(at time.Time) {
	if !m.demand.Hold || !m.demand.HoldTimed || m.demand.HoldUntil.IsZero() || at.Before(m.demand.HoldUntil) {
		return
	}
	m.demand.Hold = false
	m.demand.HoldTimed = false
	m.demand.HoldReason = ""
	m.demand.HoldCodec = ""
	m.demand.HoldUntil = time.Time{}
	m.demand.Since = at
	if !m.demand.Listening {
		m.demand.GraceTill = at
	}
}

// DesiredAttached reports whether the station wants at least one encoder
// attached. Grace is a transport lease and only keeps an already attached
// station alive until its deadline.
func (m *Machine) DesiredAttached(at time.Time) bool {
	m.ExpireHold(at)
	if m.demand.Listening || m.demand.Hold {
		return true
	}
	if m.demand.GraceTill.IsZero() || !at.Before(m.demand.GraceTill) {
		return false
	}
	return m.transport.Phase == TransportAttached || m.transport.Phase == TransportAttaching
}

// Transport returns a copy of the last observed transport state.
func (m *Machine) Transport() Transport { return m.transport.Clone() }

// ObserveTransport records an observed source phase. It is an observation, not
// a desired-state command.
func (m *Machine) ObserveTransport(phase TransportPhase, bootID, token string, slot SlotID, at time.Time) {
	m.transport.Phase = phase
	m.transport.BootID = bootID
	m.transport.ActiveToken = token
	m.transport.ActiveSlot = slot
	if at != (time.Time{}) {
		m.transport.ActiveAt = at
	}
}

// SetControllerToken records the mixer source-controller token accepted for
// the current attached source. ActiveToken remains the last observed slot token.
func (m *Machine) SetControllerToken(token string) { m.transport.ControllerToken = token }

// SetTransportGeneration records the latest mixer generation seen in readback.
func (m *Machine) SetTransportGeneration(gen uint64) {
	if gen > m.transport.Generation {
		m.transport.Generation = gen
	}
}

// SetSourceDirty marks the source transport as requiring a clean/reset before
// any attach may be dispatched.
func (m *Machine) SetSourceDirty(reason string) {
	m.transport.Phase = TransportDirty
	m.transport.DirtyReason = reason
}

// ClearSourceDirty clears the dirty marker after a confirmed clean/reset.
func (m *Machine) ClearSourceDirty() { m.transport.DirtyReason = "" }

// SetSourceError records the latest transport error without hiding the phase.
func (m *Machine) SetSourceError(err string) { m.transport.LastError = err }

// ClearSourceError clears the last transport error.
func (m *Machine) ClearSourceError() { m.transport.LastError = "" }

// PickerHealth returns the current picker health.
func (m *Machine) PickerHealth() PickerHealth { return m.picker }

// RecordPickerSuccess marks the picker healthy.
func (m *Machine) RecordPickerSuccess() {
	m.picker = PickerHealth{OK: true}
}

// RecordPickerFailure marks picker selection degraded until retryAfter elapses.
func (m *Machine) RecordPickerFailure(err string, at time.Time, retryAfter time.Duration) {
	retry := at
	if retryAfter > 0 {
		retry = at.Add(retryAfter)
	}
	m.picker = PickerHealth{OK: false, LastError: err, RetryAt: retry}
}

// Directive returns a copy of the stored directive, if any.
func (m *Machine) Directive() *Directive {
	if m.directive == nil {
		return nil
	}
	copyDirective := *m.directive
	return &copyDirective
}

// SetDirective replaces the persisted operator directive.
func (m *Machine) SetDirective(d *Directive) {
	if d == nil {
		m.directive = nil
		return
	}
	copyDirective := *d
	m.directive = &copyDirective
}

// ClearDirective removes the operator directive.
func (m *Machine) ClearDirective() { m.directive = nil }

// SelectionPlan resolves who selects the next unpicked slot. The directive is
// an operator requirement for the picks it covers, not a permanent authority
// flip. A picker failure degrades to rotation without consuming the directive.
func (m *Machine) SelectionPlan(at time.Time) SelectionPlan {
	m.ExpireHold(at)
	plan := SelectionPlan{Authority: AuthorityRotation, Effective: AuthorityRotation}
	if d := m.directive; d != nil && d.Active() {
		plan.Authority = AuthorityPicker
		plan.Effective = AuthorityPicker
		plan.DirectiveActive = true
		plan.DirectiveGeneration = d.Generation
	} else if m.demand.Listening || m.policy.PickOffAir {
		plan.Authority = AuthorityPicker
		plan.Effective = AuthorityPicker
	}
	if plan.Effective == AuthorityPicker && !m.pickerAllowed(at) {
		plan.Effective = AuthorityRotation
		plan.DegradedReason = "picker_failed"
	}
	return plan
}

func (m *Machine) pickerAllowed(at time.Time) bool {
	if m.picker.OK {
		return true
	}
	return !m.picker.RetryAt.IsZero() && !at.Before(m.picker.RetryAt)
}

// ProductState returns the two-bit product summary for the next selection and
// effective listening demand. Transport phases and degraded reasons are
// overlays outside these two bits.
func (m *Machine) ProductState(at time.Time) ProductState {
	plan := m.SelectionPlan(at)
	return ProductState{
		Pick:      plan.Effective == AuthorityPicker,
		Listening: m.demand.Listening,
	}
}

// CommitSlot materialises a committed slot. It records picker selection
// history, consumes one directive step when the selection was a directive pick,
// and enqueues the slot as the next committed selection.
func (m *Machine) CommitSlot(slot Slot, at time.Time) (*Slot, error) {
	if slot.ID == "" {
		return nil, errors.New("slot id is empty")
	}
	if slot.TrackID == "" {
		return nil, errors.New("slot track id is empty")
	}
	if _, exists := m.slots[slot.ID]; exists {
		return nil, fmt.Errorf("duplicate slot %s", slot.ID)
	}
	if slot.Origin == OriginDirective {
		if m.directive == nil || !m.directive.Active() ||
			(slot.DirectiveGeneration != 0 && slot.DirectiveGeneration != m.directive.Generation) {
			return nil, errors.New("directive selection without an active directive generation")
		}
		if slot.DirectiveGeneration == 0 {
			slot.DirectiveGeneration = m.directive.Generation
		}
	}
	slot.Status = SlotCommitted
	copySlot := slot
	m.slots[slot.ID] = &copySlot
	m.queue = append(m.queue, slot.ID)
	if slot.Origin.IsPickerOrigin() {
		m.selections = append(m.selections, Selection{
			SlotID:              slot.ID,
			TrackID:             slot.TrackID,
			Origin:              slot.Origin,
			DirectiveGeneration: slot.DirectiveGeneration,
			CommittedAt:         at,
			YearEscape:          slot.YearEscape,
			StyleEscape:         slot.StyleEscape,
		})
	}
	if slot.Origin == OriginDirective && m.directive != nil &&
		m.directive.Generation == slot.DirectiveGeneration {
		m.directive.Remaining--
	}
	return m.slotCopy(slot.ID), nil
}

// DispatchSlot marks a committed slot as handed to the transport. Dispatched
// slots are frozen from silent replacement.
func (m *Machine) DispatchSlot(id SlotID) error {
	slot, ok := m.slots[id]
	if !ok {
		return ErrSlotNotFound
	}
	if slot.Status != SlotCommitted {
		return fmt.Errorf("slot %s is %s, not committed", id, slot.Status)
	}
	slot.Status = SlotDispatched
	return nil
}

// CancelSlot cancels a slot before it starts. A picker selection is removed
// from soft history, and a consumed directive step is refunded when the same
// directive generation is still stored.
func (m *Machine) CancelSlot(id SlotID) error {
	slot, ok := m.slots[id]
	if !ok {
		return ErrSlotNotFound
	}
	switch slot.Status {
	case SlotPlanned, SlotCommitted, SlotDispatched:
	default:
		return fmt.Errorf("slot %s already %s", id, slot.Status)
	}
	slot.Status = SlotCancelled
	m.queue = removeSlotID(m.queue, id)
	for i := range m.selections {
		if m.selections[i].SlotID == id {
			m.selections[i].Cancelled = true
		}
	}
	if slot.Origin == OriginDirective && m.directive != nil &&
		m.directive.Generation == slot.DirectiveGeneration {
		m.directive.Remaining++
	}
	return nil
}

// ResetDispatched returns dispatched queued slots to committed after the
// transport has confirmed it cleared its waiting requests.
func (m *Machine) ResetDispatched() {
	for _, id := range m.queue {
		if slot, ok := m.slots[id]; ok && slot.Status == SlotDispatched {
			slot.Status = SlotCommitted
		}
	}
}

// AdoptCurrent installs a live observed source as the current slot/airing
// during startup recovery. It never records a new picker selection.
func (m *Machine) AdoptCurrent(slot Slot, startedAt time.Time, offset time.Duration, heardAt time.Time, bootID, token string, generation uint64) error {
	if slot.ID == "" || slot.TrackID == "" {
		return errors.New("adopted slot is missing identity")
	}
	if m.current != "" {
		return errors.New("adopt requires no active current slot")
	}
	if _, exists := m.slots[slot.ID]; exists {
		return fmt.Errorf("adopted slot %s collides with history", slot.ID)
	}
	slot.Status = SlotCurrent
	copySlot := slot
	m.slots[slot.ID] = &copySlot
	m.current = slot.ID
	m.airings = append(m.airings, Airing{
		SlotID:           slot.ID,
		TrackID:          slot.TrackID,
		Origin:           slot.Origin,
		StartedAt:        startedAt,
		Observed:         true,
		Heard:            true,
		FirstHeardAt:     heardAt,
		FirstHeardOffset: offset,
	})
	if n := slotIDSeq(string(slot.ID)); n > m.nextSeq {
		m.nextSeq = n
	}
	m.transport.Phase = TransportAttached
	m.transport.Generation = generation
	m.transport.BootID = bootID
	m.transport.ActiveToken = token
	m.transport.ActiveSlot = slot.ID
	m.transport.ActiveAt = heardAt
	return nil
}

func slotIDSeq(id string) uint64 {
	i := strings.LastIndexByte(id, '-')
	if i < 0 || i == len(id)-1 {
		return 0
	}
	n, err := strconv.ParseUint(id[i+1:], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// HistorySeed is one persisted play entry restored into the runtime timeline at
// startup so picker/rotation guards and budgets survive a process restart.
type HistorySeed struct {
	TrackID     string
	Origin      Origin
	Skipped     bool
	YearEscape  bool
	StyleEscape bool
}

// SeedHistory appends restored historical airings/selections without creating
// current slots or emitting events.
func (m *Machine) SeedHistory(seeds []HistorySeed) {
	for i, seed := range seeds {
		if seed.TrackID == "" {
			continue
		}
		id := SlotID(fmt.Sprintf("h-%d", i+1))
		origin := seed.Origin
		if origin == "" {
			origin = OriginPicker
		}
		slot := &Slot{ID: id, TrackID: seed.TrackID, Origin: origin, Status: SlotEnded}
		m.slots[id] = slot
		at := time.Unix(0, 0).UTC()
		m.airings = append(m.airings, Airing{
			SlotID:    id,
			TrackID:   seed.TrackID,
			Origin:    origin,
			StartedAt: at,
			EndedAt:   at,
			Skipped:   seed.Skipped,
		})
		if origin.IsPickerOrigin() {
			m.selections = append(m.selections, Selection{
				SlotID:      id,
				TrackID:     seed.TrackID,
				Origin:      origin,
				YearEscape:  seed.YearEscape,
				StyleEscape: seed.StyleEscape,
			})
		}
	}
}

// StartAiring makes a slot current and appends its logical airing. Any active
// prior airing ends as transitioned. Calling it for the same already-active
// slot is idempotent and returns the existing airing.
func (m *Machine) StartAiring(id SlotID, at time.Time, observed, offAir bool) (*Airing, error) {
	slot, ok := m.slots[id]
	if !ok {
		return nil, ErrSlotNotFound
	}
	if slot.Status == SlotCancelled {
		return nil, fmt.Errorf("slot %s is cancelled", id)
	}
	for i := range m.airings {
		if m.airings[i].SlotID != id {
			continue
		}
		if m.airings[i].Active() {
			copyAiring := m.airings[i]
			return &copyAiring, nil
		}
		return nil, fmt.Errorf("slot %s already aired", id)
	}
	if m.current != "" && m.current != id {
		previous := m.current
		if err := m.endAiring(previous, at, EndTransitioned, false); err != nil {
			return nil, err
		}
		if prev, ok := m.slots[previous]; ok {
			prev.Status = SlotEnded
		}
	}
	m.queue = removeSlotID(m.queue, id)
	slot.Status = SlotCurrent
	m.current = id
	m.airings = append(m.airings, Airing{
		SlotID:    id,
		TrackID:   slot.TrackID,
		Origin:    slot.Origin,
		StartedAt: at,
		Observed:  observed,
		OffAir:    offAir,
	})
	copyAiring := m.airings[len(m.airings)-1]
	return &copyAiring, nil
}

// MarkHeard records the first delivered offset for a slot's airing. Repeated
// handoffs or multiple listeners are idempotent and never add a second play.
func (m *Machine) MarkHeard(id SlotID, at time.Time, offset time.Duration) error {
	for i := len(m.airings) - 1; i >= 0; i-- {
		if m.airings[i].SlotID != id {
			continue
		}
		if !m.airings[i].Heard {
			m.airings[i].Heard = true
			m.airings[i].FirstHeardAt = at
			m.airings[i].FirstHeardOffset = offset
		}
		return nil
	}
	return ErrSlotNotFound
}

// EndAiring ends the newest active airing for a slot and updates its slot
// status. Skipped airings remain in recency guards but leave soft history.
func (m *Machine) EndAiring(id SlotID, at time.Time, reason EndReason, skipped bool) error {
	if err := m.endAiring(id, at, reason, skipped); err != nil {
		return err
	}
	if slot, ok := m.slots[id]; ok {
		slot.Status = SlotEnded
	}
	return nil
}

func (m *Machine) endAiring(id SlotID, at time.Time, reason EndReason, skipped bool) error {
	found := false
	for i := len(m.airings) - 1; i >= 0; i-- {
		if m.airings[i].SlotID != id || !m.airings[i].Active() {
			continue
		}
		m.airings[i].EndedAt = at
		m.airings[i].EndReason = reason
		if skipped || reason == EndSkipped {
			m.airings[i].Skipped = true
		}
		found = true
		break
	}
	if m.current == id {
		m.current = ""
	}
	if !found {
		return ErrSlotNotFound
	}
	return nil
}

// MarkAiringSkipped marks the newest airing of a slot skipped after it has
// already ended (for example after an observed skip transition).
func (m *Machine) MarkAiringSkipped(id SlotID, at time.Time) error {
	for i := len(m.airings) - 1; i >= 0; i-- {
		if m.airings[i].SlotID != id {
			continue
		}
		if m.airings[i].Skipped {
			return nil
		}
		m.airings[i].Skipped = true
		if m.airings[i].EndedAt.IsZero() {
			m.airings[i].EndedAt = at
		}
		if m.airings[i].EndReason == "" || m.airings[i].EndReason == EndTransitioned {
			m.airings[i].EndReason = EndSkipped
		}
		return nil
	}
	return ErrSlotNotFound
}

// SkipCurrent marks the current airing skipped and clears current. Selection
// of the replacement is a separate decision by the caller.
func (m *Machine) SkipCurrent(at time.Time) (*Slot, error) {
	if m.current == "" {
		return nil, ErrNoCurrent
	}
	id := m.current
	slot, ok := m.slots[id]
	if !ok {
		return nil, ErrSlotNotFound
	}
	if err := m.endAiring(id, at, EndSkipped, true); err != nil {
		return nil, err
	}
	slot.Status = SlotEnded
	copySlot := *slot
	return &copySlot, nil
}

// Slot returns a copy of one slot.
func (m *Machine) Slot(id SlotID) (*Slot, bool) {
	slot, ok := m.slots[id]
	if !ok {
		return nil, false
	}
	copySlot := *slot
	return &copySlot, true
}

// CurrentSlot returns the current slot, if any.
func (m *Machine) CurrentSlot() *Slot {
	if m.current == "" {
		return nil
	}
	return m.slotCopy(m.current)
}

// QueuedSlots returns committed/dispatched not-yet-started slots in order.
func (m *Machine) QueuedSlots() []Slot {
	out := make([]Slot, 0, len(m.queue))
	for _, id := range m.queue {
		if slot := m.slotCopy(id); slot != nil {
			out = append(out, *slot)
		}
	}
	return out
}

// NextSlotID returns the next free slot id.
func (m *Machine) NextSlotID(prefix string) SlotID {
	m.nextSeq++
	if prefix == "" {
		prefix = "s"
	}
	return SlotID(fmt.Sprintf("%s-%d", prefix, m.nextSeq))
}

// Snapshot returns a projection-ready copy of the station history.
func (m *Machine) Snapshot() Snapshot {
	airings := append([]Airing(nil), m.airings...)
	selections := append([]Selection(nil), m.selections...)
	queued := m.QueuedSlots()
	var current *Slot
	if m.current != "" {
		current = m.slotCopy(m.current)
	}
	return Snapshot{
		Airings:    airings,
		Selections: selections,
		Current:    current,
		Queued:     queued,
	}
}

func (m *Machine) slotCopy(id SlotID) *Slot {
	slot, ok := m.slots[id]
	if !ok {
		return nil
	}
	copySlot := *slot
	return &copySlot
}

func removeSlotID(ids []SlotID, target SlotID) []SlotID {
	out := ids[:0]
	for _, id := range ids {
		if id != target {
			out = append(out, id)
		}
	}
	return out
}

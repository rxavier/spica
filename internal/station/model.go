// Package station holds the station runtime domain model: slots, airings,
// selection authority, demand, transport observations and pure picker
// projections. It deliberately does not talk to Liquidsoap, Icecast or the
// filesystem.
package station

import "time"

// SlotID identifies one programming decision for its whole lifetime.
type SlotID string

// OperationID identifies one durable external intent.
type OperationID string

// Origin records who selected a slot. It is fixed at materialisation.
type Origin string

const (
	OriginPicker    Origin = "picker"
	OriginDirective Origin = "directive"
	OriginRotation  Origin = "rotation"
	OriginOperator  Origin = "operator"
)

// IsPickerOrigin reports whether the selection belongs to the picker's
// selection history rather than transport rotation.
func (o Origin) IsPickerOrigin() bool {
	return o == OriginPicker || o == OriginDirective
}

// SlotStatus is the programming lifecycle of a slot, independent of audio
// delivery.
type SlotStatus string

const (
	SlotPlanned    SlotStatus = "planned"
	SlotCommitted  SlotStatus = "committed"
	SlotDispatched SlotStatus = "dispatched"
	SlotCurrent    SlotStatus = "current"
	SlotEnded      SlotStatus = "ended"
	SlotCancelled  SlotStatus = "cancelled"
)

// EndReason records why an airing stopped.
type EndReason string

const (
	EndCompleted    EndReason = "completed"
	EndTransitioned EndReason = "transitioned"
	EndSkipped      EndReason = "skipped"
	EndInterrupted  EndReason = "interrupted"
	EndFailed       EndReason = "failed"
)

// CueSnapshot is the frozen audio policy that applied when a slot was
// materialised. Later settings changes must not change it.
type CueSnapshot struct {
	Preset            string
	HasCue            bool
	CueIn             time.Duration
	CueOut            time.Duration
	FadeIn            time.Duration
	FadeOut           time.Duration
	FadeOutStartNext  time.Duration
	FadeOutDelay      time.Duration
	EffectiveDuration time.Duration
	GainDB            *float64
}

// Slot is one programming decision.
type Slot struct {
	ID                  SlotID
	TrackID             string
	URI                 string
	BaseURI             string
	Origin              Origin
	Reason              string
	DegradedReason      string
	DirectiveGeneration int64
	// PickDetail is the picker diagnostic detail retained until the selection
	// commit is recorded in the pick ledger.
	PickDetail        map[string]any
	ResetStyleAnchor  bool
	DirectiveUnusable bool
	YearEscape        bool
	StyleEscape       bool
	Cue               CueSnapshot
	PlannedStart      time.Time
	Status            SlotStatus
}

// Selection is the immutable record of a committed picker or directive pick.
// Rotation selections are absent by definition.
type Selection struct {
	SlotID              SlotID
	TrackID             string
	Origin              Origin
	DirectiveGeneration int64
	CommittedAt         time.Time
	Cancelled           bool
	YearEscape          bool
	StyleEscape         bool
}

// Airing is one logical exposure of a slot on the station clock. It can be an
// off-air projected airing or an observed attached airing. Delivery attempts
// are recorded separately by the transport layer.
type Airing struct {
	SlotID           SlotID
	TrackID          string
	Origin           Origin
	StartedAt        time.Time
	EndedAt          time.Time
	Observed         bool
	OffAir           bool
	Skipped          bool
	EndReason        EndReason
	Heard            bool
	FirstHeardAt     time.Time
	FirstHeardOffset time.Duration
}

// Active reports whether the airing has not ended yet.
func (a Airing) Active() bool { return a.EndedAt.IsZero() }

// Terminal reports whether the airing has an explicit end reason.
func (a Airing) Terminal() bool { return a.EndReason != "" }

// ListeningSource identifies one demand signal.
type ListeningSource string

const (
	SourceRelay     ListeningSource = "relay"
	SourceBrowser   ListeningSource = "browser"
	SourceExternal  ListeningSource = "external"
	SourceOperator  ListeningSource = "operator_hold"
	SourceHeartbeat ListeningSource = "heartbeat"
)

// Demand is the effective demand state. Sources is kept for diagnostics; the
// actor derives Listening from them and timestamps.
type Demand struct {
	Listening  bool
	Sources    map[ListeningSource]int
	Hold       bool
	HoldTimed  bool
	HoldReason string
	HoldCodec  string
	HoldUntil  time.Time
	Since      time.Time
	GraceTill  time.Time
}

// Clone returns a copy of the demand sources.
func (d Demand) Clone() Demand {
	out := d
	out.Sources = make(map[ListeningSource]int, len(d.Sources))
	for k, v := range d.Sources {
		out.Sources[k] = v
	}
	return out
}

// TransportPhase is the station-level source phase. Encoder mounts have their
// own states.
type TransportPhase string

const (
	TransportParked    TransportPhase = "parked"
	TransportAttaching TransportPhase = "attaching"
	TransportAttached  TransportPhase = "attached"
	TransportDetaching TransportPhase = "detaching"
	TransportDirty     TransportPhase = "dirty"
	TransportUnknown   TransportPhase = "unknown"
)

// MountState is one encoder attachment (codec/mount).
type MountState struct {
	Codec      string
	Phase      TransportPhase
	Token      string
	AttachedAt time.Time
	FirstByte  time.Time
	LastError  string
}

// Transport is the observed/desired source and mount state.
type Transport struct {
	Phase           TransportPhase
	Generation      uint64
	BootID          string
	ControllerToken string
	ActiveToken     string
	ActiveSlot      SlotID
	ActiveAt        time.Time
	DirtyReason     string
	LastError       string
	Mounts          map[string]MountState
}

// Clone returns a copy with an independent Mounts map.
func (t Transport) Clone() Transport {
	out := t
	out.Mounts = make(map[string]MountState, len(t.Mounts))
	for k, v := range t.Mounts {
		out.Mounts[k] = v
	}
	return out
}

// PickerHealth is the last observed picker selection health.
type PickerHealth struct {
	OK        bool
	LastError string
	RetryAt   time.Time
}

// Authority is who should choose the next slot.
type Authority string

const (
	AuthorityPicker   Authority = "picker"
	AuthorityRotation Authority = "rotation"
)

// Directive is an operator request that the next remaining selections are
// picker decisions filtered by the operator's direction.
type Directive struct {
	Generation  int64
	Kind        string
	Direction   string
	ReferenceID string
	AnchorID    string
	Remaining   int
}

// Active reports whether the directive still requests picks.
func (d *Directive) Active() bool {
	return d != nil && d.Remaining > 0 && d.ReferenceID != ""
}

// SelectionPlan is the resolved selector for the next unpicked slot.
type SelectionPlan struct {
	Authority           Authority
	Effective           Authority
	DegradedReason      string
	DirectiveActive     bool
	DirectiveGeneration int64
}

// ProductState is the two-bit summary shown to operators:
// pick/no-pick × listening/idle. Transport phases are overlays, not part of
// this pair.
type ProductState struct {
	Pick      bool
	Listening bool
}

// Policy is the resolved station policy that affects station state. Cue
// details are frozen into slots and are not consulted after materialisation.
type Policy struct {
	PickOffAir bool
	IdleGrace  time.Duration
	Codecs     []string
}

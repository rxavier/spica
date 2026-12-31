# Station state, handoff and selection design

This document describes the station runtime model. It replaces the scattered
synthetic-clock, now-file, queue-slot, marker-file and live/synthetic control paths with
one station actor, durable slot/airing records, an observed transport, and pure
projections for picker logic.

## First principles

A station is a **program stream**: a sequence of planned slots, a playhead, and a way to
render that playhead to listeners. Selection is a separate concern from playback and
from whether anyone is listening.

Five things must not be conflated:

1. **Demand and listening intent** — who wants audio now.
2. **Selection authority** — what chooses the next slot: picker or rotation.
3. **Slots** — immutable programming decisions with frozen cues and a lifecycle.
4. **Playhead and transport** — what audio is actually playing, or the wall-clock
   projection when detached.
5. **Exposure/audit records** — what was selected, what was delivered, and when a slot
   was exposed to listeners.

The product state is the pair `(pick/no-pick) × (listening/idle)`. Transport phases,
idle grace, dirty source state, degraded picker health, directives and operator holds
are overlays, not hidden bits in that pair.

## Listening and demand

`Listening` means a playback session is actively consuming audio and has been
confirmed recently by delivered bytes.

- Active relay sessions and external mount listeners count only while bytes flow and
  the observation is fresh.
- A fresh browser heartbeat counts only while tied to an active playback session.
- Paused, stopped or stalled sessions do not count.
- An explicit client stop is negative intent and suppresses reattachment until a new
  play action.
- An unreachable or stale Icecast snapshot is `unknown`, not zero listeners. Unknown
  must neither start nor expire the detach timer.
- Idle grace (`IdleStopS`) is a **transport lease**, not a listening state. A station
  can have `Listening=false` and still be attached while the grace timer runs.

Operator `start` is an explicit attachment hold with a reason. It does not fake
listening and does not grant selection authority.

## Selection authority and settings

Selection authority describes the next unpicked slot, not the origin of the current
slot. Current-slot origin is fixed when the slot is materialised.

The resolved selector for the next slot is:

1. A valid persisted operator directive requires picker selections for the picks it
   covers. It does not establish picker authority for unrelated decisions.
2. While listening, the picker is requested.
3. While idle, the picker is requested only if the station setting
   `always_pick` (`pick_off_air`) is on; otherwise rotation selects.
4. If picker selection is required but the picker is unhealthy, the next slot is a
   rotation slot with an explicit `degraded_reason=picker_failed`. The authority does
   not flip permanently; the picker is retried at the next selection boundary with
   backoff. No pick history, budget or directive step is consumed by a failed pick.

An unusable directive (missing reference tag/embedding or no candidate pool) is
cleared. A directive in an idle rotation-policy state still requires picker selections
while active, and the UI states that it can be consumed off air.

Settings changes affect future materialised slots. The cue policy, gain, effective
duration and selection authority are frozen into the slot when it is materialised; a
settings change never moves the current slot's end or changes its origin.

## Slots, airings and playhead

A **slot** has:

- a stable slot ID, track ID/URI, origin (`picker`, `directive`, `rotation`,
  `operator`), reason and optional degraded reason;
- frozen cue points, gain, effective duration and policy revision;
- lifecycle: `planned → committed → dispatched → current → ended`, or `cancelled`
  before it started.

The head distinguishes:

- `planned` next — chosen but not externally visible;
- `committed` next — frozen selection;
- `dispatched` next — handed to the mixer and therefore no longer safe to silently
  replace;
- current slot, plus overlap during crossfades;
- observed playhead when attached; projected playhead when detached.

While attached, **observed playback is authoritative for what is audible**. The wall
clock may predict a boundary and prepare the next slot, but it does not declare a slot
heard or current while the mixer is still on another slot. Late, duplicate or unknown
metadata tokens are handled explicitly: a known slot may be adopted early/late;
unknown audio is quarantined/stopped and recorded as a conflict.

While detached, the playhead is projected by monotonic wall-clock from the last
observed/current slot using frozen effective durations. No audio is decoded.

An **airing** records one logical start/end of a slot. A slot can have delivery attempts
and per-mount observations, but it has one logical airing and one ledger identity.
Handoff attaches audio to an existing slot/airing; it never creates a second play.
Exposure (`first_heard_at`, `first_heard_offset`) is recorded idempotently when bytes
are actually delivered. We do not claim to know whether a human heard a track.

## The four product states

| State | Selector for next slot | Desired transport | Playhead | Picker projections |
|---|---|---|---|---|
| Pick + Listening | Picker (unless unhealthy → degraded rotation) | Attach demanded mounts | Observed | All-origin hard guards; picker selection budgets; contiguous context |
| Pick + Idle | Picker (when `pick_off_air` on) | Detached after grace; attached during grace | Projected when detached; observed during grace | Same; off-air picker airings are logical airings |
| NoPick + Listening | Rotation (configured or degraded) | Attach demanded mounts | Observed | Rotation airings count in guards/context but not picker budgets |
| NoPick + Idle | Rotation | Detached after grace; attached during grace | Projected when detached | Rotation airings count in guards/context but not picker budgets |

Changing `Listening` changes the selector for future selections; it never rewrites the
origin of the current slot or its history. Idle grace and attach/detach/error phases are
overlays in diagnostics and API state.

## Guards, penalties and context

Three pure projections over the durable history:

1. **Airing recency (hard guards)** — slots that actually started on the station clock,
   current and committed queued slots. Includes rotation, off-air and slots skipped
   after starting; excludes slots cancelled before starting. Used by both picker and
   rotation; current and queued slots are always blocked. Listener state has no effect.
2. **Picker selection history (soft budgets and penalties)** — committed picker and
   directive selections in selection order. Excludes rotation and cancelled-before-start
   selections; excludes selections skipped after airing from soft penalties/context.
   A picker choice counts when committed as a selection, not when heard. A pre-start
   displaced selection is refunded/removed. Directives are consumed atomically only for
   committed selections they affected.
3. **Acoustic context** — the last up to four contiguous non-skipped airings regardless
   origin, with the current slot included once. Rotation is real acoustic context; do
   not skip over it to reach an older picker slot.

Rotation affects hard guards and context but never consumes picker soft budgets or
directive steps.

## Commands and failure handling

External actions (mixer commands, Icecast changes) are not rolled back. Every command is
persisted as an intent with an operation ID and generation, performed idempotently
using that token, then its observation is recorded. A timeout is resolved by querying
actual state, never by replaying a non-idempotent skip/enqueue.

Skip now has one path in every state:

- if a committed next slot exists, target it without adding a duplicate request;
- otherwise materialise the next slot using the current selector (planned rotation
  policy does not secretly invoke the picker; picker failure degrades to rotation);
- an un-audible attach attempt is cancelled rather than recorded as a played/skipped
  track;
- the old slot remains physically current until the cut is acknowledged, then ends with
  reason `operator_skipped`; it remains in hard airing guards, leaves picker soft
  history and context, and keeps any exposure/offset evidence;
- a pre-start displaced directive selection refunds its directive step.

Demand changes, directives, skip, settings and mixer events are serialized by the actor.
External workers return generation-tagged completions; stale completions are rejected.
The actor never blocks on picker inference, network, mixer or Icecast work.

## Transport and handoff protocol

The mixer is a dumb renderer with one serialized source controller per station:

- Reset/attach/detach are operations inside the mixer script, carrying expected source
  generation and mixer boot ID. Old-generation and previous-boot commands are rejected.
- Requests are pushed through the control operation, not through a polled queue file
  that can race a reset.
- Every request carries a dedicated slot/attach token (`liq_slot_id` / attach nonce)
  that is read from a control readback, not parsed from display titles.
- A consuming dummy staging output is not used as readiness evidence.

Attach:

1. Snapshot the target from the current playhead and persist an attach intent with
   unique token/generation and requested offset.
2. Refuse to attach while source state is dirty/unknown; clean or recreate the source.
3. If the controller restarted while a matching healthy source is live, adopt it and do
   not cut listeners.
4. Send one serialized operation that clears residual requests/prefetch, resolves/parks
   the exact request without consuming audio, and starts source/encoder once. If the
   running slot expires or a skip/directive arrives before commit, invalidate the
   attempt and re-evaluate the target; never start an expired slot.
5. Verify levels separately: command accepted, source token active, encoder connected,
   Icecast publishing bytes, relay delivering. Adding another codec mount starts only
   that encoder at the source playhead; it never resets the source.
6. Once bytes were delivered, a failure is a partial exposure; keep one logical slot
   and record delivery attempts/offsets. Do not silently replay a second play.

Detach:

1. After demand/hold end and grace expiry, stop unneeded encoders and reset/clear the
   source (current, waiting, prefetched, staged requests).
2. Confirm the source is clean. Ambiguous/timeout results become visible
   `source_dirty`/unknown; attach refuses to dispatch into that state. A fresh source
   generation is the fallback guarantee when soft reset cannot be confirmed.
3. If a listener returns during detach, wait for confirmed clean/off and then attach at
   a fresh computed offset. Never start a second attach concurrently with a dirty
   source.

## Persistence, recovery and observability

The actor is the sole writer of slots, airings, exposures, directives, pool order and
history. External transport operations are intents followed by observations; the log is
append-only/idempotent by slot/airing/operation IDs. On startup, load persisted state,
then observe actual mixer/Icecast before choosing desired state. Adopt a healthy matching
live source; after mixer restart rebuild mounts and attach at a fresh offset if there is
demand. Off-air controller downtime records a gap and materialises fresh state instead
of backfilling every missed slot.

Per-station status exposes:

- product state, selector authority/reason, picker health and pending directive;
- demand sources and timestamps, grace deadline and holds;
- source and per-mount transport desired/actual, generation, boot ID, active token;
- observed/projected slot and offset, requested vs confirmed offset, first-byte latency;
- dirty source, retry counts, last errors and timestamps.

Alerts fire on stuck conditions: demand with no mount, dirty source that does not
clear, repeated attach failures, publishing without a known token, bytes with no demand,
mismatched relay/mount counts, pending directive with degraded picker. Health must not
report `ok` when a station cannot attach.

## Past incidents addressed

- Parked source/wrong handoff after idle stop: dirty-source gate, serialized reset/attach
  with generation, token verification, observed playhead.
- Consuming stage/timing races and crossfade leaks: no consuming readiness output, token
  keyed transitions, commit-time target re-evaluation.
- Timeout replay and queue-file races: mixer-side serialized operations with boot ID and
  idempotent tokens; no polled file in the authoritative path.
- Duplicate plays/boundary hacks: single writer, stable slot/airing identity, idempotent
  exposure updates, no title matching.
- Stop button/reattach loops: explicit negative stop intent, demand hysteresis and
  paused/stalled exclusion.
- Separate rotation/picker guard drift: explicit airing-recency, picker-budget and
  contiguous-context projections.
- Silent fallback/error concealment: picker failure, dirty source and unknown transport
  are first-class observable states with reasons.

## Testing requirements

1. Pure tests for all four product states, overlays and transition holes: listener
   joins/leaves during grace/attach/detach, policy changes with planned/committed next,
   directives and skip in every state, picker failure/recovery, settings mid-slot,
   controller/mixer restart, stale completions.
2. A stateful fake transport that models parked current, waiting/prefetched requests,
   consuming outputs, encoder buffers, delayed/duplicate metadata, ambiguous timeouts,
   boot/generation changes, per-mount attachment and paused/stalled client sessions.
3. Real Liquidsoap + Icecast integration tests in CI with a short idle timeout and
   time-coded audio decoded from listener streams for each codec. Assert cue position
   within tolerance, no old fragment/duplicate/skip, one logical slot/airing entry, and
   no stale audio across repeated idle/live, skip/directive and restart cycles.

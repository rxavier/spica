"""The station clock when nobody is listening.

A station that is on air is driven by Liquidsoap: it decodes a track and stamps the
now file. With no listeners, keeping Liquidsoap decoding just to advance the ledger
and pick the next song costs a core-percent or two per station. This module owns the
same clock in Python while the station is off air: it advances by duration, picks,
records the same now and history entries, and leaves Liquidsoap completely idle.

Going live is a handoff, not a restart. The synthetic current track is pushed into
the request queue with `liq_cue_in` set to its elapsed time, so Liquidsoap starts it
at the listener's real position instead of at the beginning.
"""

from __future__ import annotations

import logging
import os
import threading
import time
from dataclasses import dataclass

from . import (
    config,
    gain,
    icecast,
    ledger,
    mixer,
    picker,
    plays,
    pool,
    presence,
    queue,
    store,
    subsonic,
)
from .atomic import atomic_write
from .picker.schemas import Pick
from .queries import tracks as track_queries

log = logging.getLogger("radio")

FAIL_BACKOFF_S = 30.0
FALLBACK_DURATION_S = 180


@dataclass
class State:
    mode: str = "live"  # "live" or "synth"
    track_id: str = ""
    uri: str = ""
    line: str = ""
    started_at: float = 0.0
    duration: int = 0
    retry_at: float = 0.0
    live_at: float = 0.0


_states: dict[str, State] = {}
_locks: dict[str, threading.Lock] = {}
_locks_guard = threading.Lock()


def _lock(st: config.Station) -> threading.Lock:
    with _locks_guard:
        lock = _locks.get(st.id)
        if lock is None:
            lock = _locks[st.id] = threading.Lock()
        return lock


def _state(st: config.Station) -> State:
    return _states.setdefault(st.id, State())


def _now() -> float:
    return time.time()


def _duration(row) -> int:
    try:
        return int(row["duration"] or 0)
    except (IndexError, KeyError, TypeError, ValueError):
        return 0


def _track(st: config.Station, row) -> Pick | None:
    if row is None:
        return None
    return Pick(track=store.library().full(row), reason="Rotation", strategy="random")


def _row_for_id(track_id: str):
    return track_queries.track_by_id(store.conn(), track_id or "")


def _current_from_ledger(st: config.Station, now: float):
    """(pick, started_at, duration) from the ledger, if still on air."""
    played = queue.recent(st, 1)
    entry = played[-1] if played else {}
    track_id = str(entry.get("id") or "")
    started = ledger.parse_stamp(entry.get("t"))
    if not track_id or started is None:
        return None
    row = _row_for_id(track_id)
    track = _track(st, row)
    if track is None:
        return None
    duration = _duration(row) or int(track.duration or 0) or FALLBACK_DURATION_S
    if now >= started + duration:
        return None
    return track, started, duration


def _current_from_now(st: config.Station, now: float):
    """(pick, started_at, duration) from the stamped tail and its mtime."""
    raw = mixer.now_tail(st)
    if not raw:
        return None
    artist, title = queue.split_title(raw)
    hit = store.find_track(artist, title)
    if hit is None:
        return None
    row = _row_for_id(hit["id"])
    if row is None:
        return None
    try:
        started = st.now_file.stat().st_mtime
    except OSError:
        return None
    track = _track(st, row)
    if track is None:
        return None
    duration = _duration(row) or int(track.duration or 0) or FALLBACK_DURATION_S
    if now >= started + duration:
        return None
    return track, started, duration


def _pick_from_pool(st: config.Station, lib) -> Pick | None:
    """The playlist rotation is the fallback when the picker has nothing."""
    try:
        lines = st.pool_file.read_text(encoding="utf-8").splitlines()
    except OSError:
        return None
    for line in lines:
        track_id = subsonic.song_id(line)
        if not track_id:
            continue
        row = _row_for_id(track_id)
        if row is not None:
            return Pick(track=lib.full(row), reason="Rotation", strategy="random")
    return None


def _choose(st: config.Station) -> Pick | None:
    """The next off-air track.

    `always_pick` is only about programming: a gated station still moves through
    its rotation off air, it just does not ask the picker for a new track.
    """
    lib = store.library()
    if st.always_pick:
        picked = picker.pick_next(lib, st, queued=[])
        if picked is not None:
            return picked
    return _pick_from_pool(st, lib)


def _advance(st: config.Station, *, start: float | None = None) -> None:
    """Start one synthetic track: pick, rotate, stamp now, and record the play."""
    start = _now() if start is None else start
    state = _state(st)
    chosen = _choose(st)
    if chosen is None:
        log.warning("[%s] synthetic clock has nothing playable", st.id)
        state.duration = 0
        state.started_at = start
        state.retry_at = start + FAIL_BACKOFF_S
        state.track_id = ""
        state.uri = ""
        state.line = ""
        return

    track = chosen.track
    picked = chosen.reason != "Rotation" or chosen.strategy != "random"
    if picked:
        queue.record_pick(
            st,
            track.id,
            track.title,
            track.artist,
            chosen.reason,
            presence=presence.reason(st.id, 0),
            detail=chosen.detail(),
        )
    pool.skip_past([st], track.id, log=log.info)
    # Drain any live lines still waiting before this synthetic start, then record
    # the ledger entry before writing the now line (the app loop seeds an empty
    # ledger from the now file, so the ledger must exist first).
    for line in mixer.now_lines(st):
        plays.record(st, line)
    line = f"{track.artist} - {track.title}"
    if picked:
        plays.record_track(st, track.id, track.title, track.artist)
    else:
        plays.record_track(
            st, track.id, track.title, track.artist,
            source="fallback_rotation", why="",
        )
    for old in mixer.write_now(st, line):
        plays.record(st, old)
    try:
        os.utime(st.now_file, (start, start))
    except OSError:
        pass
    duration = int(track.duration or 0) or FALLBACK_DURATION_S
    state.mode = "synth"
    state.track_id = track.id
    state.uri = track.uri
    state.line = line
    state.started_at = start
    state.duration = duration
    state.retry_at = 0.0
    log.info("[%s] synthetic %s — %s", st.id, track.artist, track.title)


def _unlink(path) -> None:
    try:
        path.unlink()
    except OSError:
        pass


def enter(st: config.Station) -> None:
    """Take over a station that has just gone off air."""
    with _lock(st):
        state = _state(st)
        if state.mode == "synth":
            return
        now = _now()
        # No stale live pick may air after the synthetic clock's track.
        queue.clear(st)
        mixer.clear_waiting(st)
        current = _current_from_now(st, now) or _current_from_ledger(st, now)
        state.mode = "synth"
        state.live_at = 0.0
        if current is not None:
            track, started, duration = current
            state.track_id = track.track.id
            state.uri = track.track.uri
            state.line = f"{track.track.artist} - {track.track.title}"
            state.started_at = started
            state.duration = duration
            state.retry_at = 0.0
            return
        _advance(st, start=now)


def is_synthetic(st: config.Station) -> bool:
    state = _states.get(st.id)
    return bool(state is not None and state.mode == "synth")


def recently_live(st: config.Station, seconds: float = 5.0) -> bool:
    """True just after a handoff while the first Icecast snapshot may lag."""
    state = _states.get(st.id)
    if state is None or state.mode != "live" or not state.live_at:
        return False
    return time.time() - state.live_at < seconds


def startup(stations, states: dict | None = None, confirmed: bool = True) -> None:
    """Initialise every station once the app has its first Icecast snapshot."""
    snap = states if states is not None else icecast.listen_states()
    for st in stations:
        try:
            if not confirmed:
                _state(st).mode = "live"
                continue
            if icecast.live_mount(snap, st) is not None:
                _state(st).mode = "live"
            else:
                enter(st)
        except Exception as exc:  # noqa: BLE001 - one station must not stop startup
            log.warning("[%s] synthetic startup failed: %s", st.id, exc)
            _state(st).mode = "live"


def tick_all() -> None:
    """Advance every synthetic station whose current track has run out."""
    for st in store.stations():
        try:
            with _lock(st):
                state = _states.get(st.id)
                if state is None or state.mode != "synth":
                    continue
                now = _now()
                if state.duration <= 0:
                    if now >= state.retry_at:
                        _advance(st, start=now)
                    continue
                end = state.started_at + state.duration
                if now < end:
                    continue
                # A tick after a pause should not replay hours of missed tracks. If
                # we are only a little late, keep the original boundary; otherwise
                # start a fresh track now.
                _advance(st, start=end if now - end <= 5 else now)
        except Exception as exc:  # noqa: BLE001 - one bad station must not stop all
            log.warning("[%s] synthetic tick failed: %s", st.id, exc)


def _discard_handoff(st: config.Station) -> None:
    mixer.stop_stage(st)
    _unlink(st.handoff_file)
    queue.clear(st)
    mixer.clear_waiting(st)


def _wait_live_line(st: config.Station, line: str, timeout: float = 2.0) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if mixer.live_line(st) == line:
            return True
        time.sleep(0.05)
    return False


def go_live(st: config.Station, codec: str | None = None) -> bool:
    """Start a listener stream at the synthetic current track's position."""
    with _lock(st):
        state = _state(st)
        if state.mode != "synth":
            return mixer.start(st, codec)

        now = _now()
        if not (state.track_id and state.uri and state.duration > 0):
            _advance(st, start=now)
        elif now >= state.started_at + state.duration:
            _advance(st, start=now)
        if not (state.track_id and state.uri and state.duration > 0):
            log.warning("[%s] go_live without a synthetic track", st.id)
            return False

        elapsed = max(0, int(now - state.started_at))
        elapsed = min(elapsed, max(0, state.duration - 1))
        uri = gain.with_cue(state.uri, elapsed)
        try:
            atomic_write(st.handoff_file, state.line + "\n")
        except OSError:
            pass

        # Clear any stale live pick and tolerate a poll that had just parsed the
        # old queue file before it was replaced.
        had_queued = bool(queue.queued(st))
        queue.clear(st)
        waiting_before = mixer.pending_rids(st)
        mixer.clear_waiting(st)
        if had_queued or waiting_before:
            time.sleep(0.3)
            mixer.clear_waiting(st)

        before = mixer.all_rids()
        if not queue.push(st, uri, state.line):
            queue.replace(st, uri, state.line)
        rid = mixer.wait_new_request(before, uri)
        if rid is None:
            log.warning("[%s] synthetic handoff request was not ready", st.id)
            _discard_handoff(st)
            return False

        # Drive the source with the silent staging clock while no encoder is
        # connected: apply a skip if the fresh request is waiting behind a paused
        # track, then wait until the source proves the handoff line is current.
        if not mixer.start_stage(st):
            log.warning("[%s] synthetic handoff could not start staging", st.id)
            _discard_handoff(st)
            return False
        waiting = mixer.pending_rids(st)
        if waiting is None or str(rid) in waiting:
            mixer.skip(st, codec)
        if not _wait_live_line(st, state.line, timeout=2.0):
            log.warning("[%s] synthetic handoff did not switch the source", st.id)
            _discard_handoff(st)
            return False
        mixer.stop_stage(st)

        started = mixer.start(st, codec)
        if not started:
            log.warning("[%s] synthetic handoff could not start the encoder", st.id)
            # Close any codec that a partial multi-codec start may have opened.
            mixer.stop(st, codec)
            _discard_handoff(st)
            return False
        time.sleep(0.1)
        _unlink(st.handoff_file)
        state.mode = "live"
        state.live_at = time.time()
        state.retry_at = 0.0
        log.info("[%s] live at %ds of %s", st.id, elapsed, state.line)
        return True


def reset() -> None:
    """Test hook: forget every station clock."""
    _states.clear()
    _locks.clear()

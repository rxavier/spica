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
from .picker.schemas import Pick
from .queries import tracks as track_queries

log = logging.getLogger("radio")


@dataclass
class State:
    mode: str = "live"  # "live" or "synth"
    track_id: str = ""
    uri: str = ""
    line: str = ""
    started_at: float = 0.0
    duration: int = 0


_states: dict[str, State] = {}
_locks: dict[str, threading.Lock] = {}


def _lock(st: config.Station) -> threading.Lock:
    return _locks.setdefault(st.id, threading.Lock())


def enabled(st: config.Station) -> bool:
    """Only always-pick stations get a synthetic clock.

    `always_pick=False` means a station only programs while somebody can hear it;
    those keep the old silent sink in the generated script and are left alone here.
    """
    return bool(st.always_pick)


def _state(st: config.Station) -> State:
    return _states.setdefault(st.id, State())


def _now(st: config.Station) -> float:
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


def _current_from_ledger(st: config.Station, now: float) -> Pick | None:
    """The track the ledger says is on air, if it has not finished yet."""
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
    duration = _duration(row)
    if duration and now >= started + duration:
        return None
    return track


def _current_from_now(st: config.Station, now: float) -> Pick | None:
    """The last stamped title, for a station whose ledger entry was not written yet."""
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
    duration = _duration(row)
    if duration and now >= started + duration:
        return None
    return _track(st, row)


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
    lib = store.library()
    picked = picker.pick_next(lib, st, queued=[])
    if picked is not None:
        return picked
    return _pick_from_pool(st, lib)


def _advance(st: config.Station, *, start: float | None = None) -> None:
    """Start one synthetic track: pick, rotate, stamp now, and record the play."""
    start = time.time() if start is None else start
    state = _state(st)
    chosen = _choose(st)
    if chosen is None:
        log.warning("[%s] synthetic clock has nothing playable", st.id)
        state.duration = 0
        state.started_at = start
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
    mixer.write_now(st, f"{track.artist} - {track.title}")
    try:
        os.utime(st.now_file, (start, start))
    except OSError:
        pass
    plays.record_track(st, track.id, track.title, track.artist)
    duration = int(track.duration or 0) or 180
    state.mode = "synth"
    state.track_id = track.id
    state.uri = track.uri
    state.line = f"{track.artist} - {track.title}"
    state.started_at = start
    state.duration = duration
    log.info("[%s] synthetic %s — %s", st.id, track.artist, track.title)


def enter(st: config.Station) -> None:
    """Take over a station that has just gone off air."""
    if not enabled(st):
        return
    with _lock(st):
        state = _state(st)
        now = _now(st)
        # No stale live pick may air after the synthetic clock's track.
        queue.clear(st)
        mixer.clear_waiting(st)
        current = _current_from_ledger(st, now) or _current_from_now(st, now)
        state.mode = "synth"
        if current is not None:
            state.track_id = current.track.id
            state.uri = current.track.uri
            state.line = f"{current.track.artist} - {current.track.title}"
            row = _row_for_id(current.track.id)
            state.duration = _duration(row) or int(current.track.duration or 0) or 180
            state.started_at = st.now_file.stat().st_mtime if st.now_file.exists() else now
            return
        _advance(st, start=now)


def is_synthetic(st: config.Station) -> bool:
    state = _states.get(st.id)
    return bool(state is not None and state.mode == "synth" and enabled(st))


def startup(stations, states: dict | None = None) -> None:
    """Initialise every station once the app has its first Icecast snapshot."""
    from . import icecast

    snap = states if states is not None else icecast.listen_states()
    for st in stations:
        if not enabled(st):
            _state(st).mode = "live"
            continue
        if icecast.live_mount(snap, st) is not None:
            _state(st).mode = "live"
        else:
            enter(st)


def tick_all() -> None:
    """Advance every synthetic station whose current track has run out."""
    for st in store.stations():
        if not enabled(st):
            continue
        with _lock(st):
            state = _states.get(st.id)
            if state is None or state.mode != "synth":
                continue
            now = time.time()
            if state.duration <= 0:
                _advance(st, start=now)
                continue
            end = state.started_at + state.duration
            if now < end:
                continue
            # A tick after a pause should not replay hours of missed tracks. If we
            # are only a little late, keep the original boundary; otherwise start
            # a fresh track now.
            _advance(st, start=end if now - end <= 5 else now)


def go_live(st: config.Station, codec: str | None = None) -> bool:
    """Start a listener stream at the synthetic current track's position."""
    if not enabled(st):
        return mixer.start(st, codec)

    with _lock(st):
        state = _state(st)
        if state.mode != "synth":
            return mixer.start(st, codec)

        now = time.time()
        if not state.track_id or not state.uri or state.duration <= 0:
            _advance(st, start=now)
        elif now >= state.started_at + state.duration:
            _advance(st, start=now)
        if not state.track_id or not state.uri:
            return mixer.start(st, codec)

        elapsed = max(0, int(now - state.started_at))
        elapsed = min(elapsed, max(0, state.duration - 1))
        uri = gain.with_cue(state.uri, elapsed)
        queue.clear(st)
        mixer.clear_waiting(st)
        before = mixer.all_rids()
        if not queue.push(st, uri, state.line):
            queue.replace(st, uri, state.line)
        rid = mixer.wait_new_request(before)
        if rid is None:
            log.warning("[%s] synthetic handoff request was not ready", st.id)
            mixer.skip(st, codec)
        else:
            # Give the fallback a moment to take the fresh request on its own.
            # If it still sits waiting behind a paused old track, skip that track
            # so the fallback moves to it; if it already became current, skipping
            # would skip the new track itself.
            deadline = time.monotonic() + 0.3
            waiting = mixer.pending_rids(st)
            while (waiting is not None and str(rid) in waiting
                   and time.monotonic() < deadline):
                time.sleep(0.05)
                waiting = mixer.pending_rids(st)
            if waiting is None or str(rid) in waiting:
                mixer.skip(st, codec)
        started = mixer.start(st, codec)
        if started:
            state.mode = "live"
            log.info("[%s] live at %ds of %s", st.id, elapsed, state.line)
        return started


def reset() -> None:
    """Test hook: forget every station clock."""
    _states.clear()
    _locks.clear()

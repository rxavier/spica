"""Hard era-dwell escape.

The ranker's year input makes it very good at continuing the current era. Left
alone, a station can stay inside a narrow band for a long run even when the
soft ``penalize_year`` penalty is on: that penalty is local, so the cheapest
move is usually the adjacent bucket. This guard is the non-local backstop.

When the last few picks are tightly clustered in year, the next pick must come
from outside a neighbourhood around their median. The ban is held for a couple
of picks so the new era enters the context, then released; a cooldown keeps it
from firing every pick.

Unknown-year rows are not an escape while any known-year outsider fits; they are
admitted only by the last-resort pass, so a library with patchy years cannot
"leave" into a track with no year at all while a real different-era track is
available.

This is a hard guard, like the track/artist/album guards in ``memory``. It is
not a station toggle. The constants are deliberately code-level: this is the
failure-mode backstop, not a taste knob. If the ban would leave too few
candidates the radius shrinks, and if even the smallest radius is too tight the
pick falls back to the normal candidate set rather than risking silence.
"""

from __future__ import annotations

import statistics
from dataclasses import dataclass

from ..queries import tracks as track_queries
from . import penalties

WINDOW = 8
MIN_KNOWN = 6
SPAN_LIMIT = 6
BAN_RADIUS = 10
HOLD = 2
COOLDOWN = 7
MIN_CANDIDATES = 40


@dataclass
class State:
    pick: int = 0
    last_escape: int = -10**9
    center: float | None = None
    until: int = -1


_states: dict[str, State] = {}


def state(station_id: str) -> State:
    return _states.setdefault(station_id, State())


def reset(station_id: str | None = None) -> None:
    if station_id is None:
        _states.clear()
    else:
        _states.pop(station_id, None)


def recent_years(lib, picks, window: int = WINDOW) -> list[int]:
    """Known effective years of the newest ``window`` picked tracks."""
    ids = [str(entry.get("id") or "") for entry in picks][-window:]
    ids = [track_id for track_id in ids if track_id]
    if not ids:
        return []
    rows = track_queries.tracks_by_ids(
        lib.conn, ids, "id, year, mbz_year")
    by_id = {row["id"]: row for row in rows}
    out: list[int] = []
    for track_id in ids:
        row = by_id.get(track_id)
        if row is None:
            continue
        year = penalties.effective_year(row)
        if year > 0:
            out.append(year)
    return out


def _outside(rows, center: float, radius: int, *, include_unknown: bool = False) -> list:
    """Rows outside the band. Unknown years are not an escape by default: they
    would let a patchy library "leave" into a track with no year at all. They
    are admitted only by the last-resort pass."""
    out = []
    for row in rows:
        year = penalties.effective_year(row)
        if year <= 0:
            if include_unknown:
                out.append(row)
        elif abs(year - center) > radius:
            out.append(row)
    return out


def _keep_at_least(rows) -> int:
    # A small station cannot satisfy 40 outsiders; scale the floor down so the
    # guard still works without emptying the candidate set.
    return max(1, min(MIN_CANDIDATES, len(rows) // 3))


def apply(lib, station, rows, recent, *, enabled: bool = True) -> list:
    """Filter ``rows`` to leave the current era when the dwell trigger fires."""
    if not enabled or not rows:
        return rows
    st = state(station.id)
    now = st.pick
    st.pick += 1
    keep = _keep_at_least(rows)

    # A ban that was set on a previous pick still has to be honoured.
    if now < st.until and st.center is not None:
        for radius in (BAN_RADIUS, 8, 6, 4, 2):
            out = _outside(rows, st.center, radius)
            if len(out) >= keep:
                return out
        out = _outside(rows, st.center, 2, include_unknown=True)
        return out if len(out) >= keep else rows

    years = recent_years(lib, recent.picks)
    if (len(years) < MIN_KNOWN
            or max(years) - min(years) > SPAN_LIMIT
            or now - st.last_escape < COOLDOWN):
        return rows

    center = float(statistics.median(years))
    for radius in (BAN_RADIUS, 8, 6, 4, 2):
        out = _outside(rows, center, radius)
        if len(out) >= keep:
            st.last_escape = now
            st.center = center
            st.until = now + HOLD
            return out
    # Last resort: only now may an unknown-year row count as the escape.
    out = _outside(rows, center, 2, include_unknown=True)
    if len(out) >= keep:
        st.last_escape = now
        st.center = center
        st.until = now + HOLD
        return out
    return rows


__all__ = ["BAN_RADIUS", "COOLDOWN", "HOLD", "MIN_CANDIDATES", "MIN_KNOWN",
           "SPAN_LIMIT", "WINDOW", "State", "apply", "recent_years", "reset",
           "state"]

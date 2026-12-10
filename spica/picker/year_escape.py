"""Hard year escape.

The ranker's year input makes it very good at continuing the current era. Left
alone, a station can stay inside a narrow band for a long run even when the
soft ``penalize_year`` penalty is on: that penalty is local, so the cheapest
move is usually the adjacent bucket. This guard is the non-local backstop.

When the last few picks are tightly clustered in year, the next pick must come
from outside a neighbourhood around their median. The trigger has three
checkpoints: three picks in the same year, four within two years, and six within
six. The first matching suffix wins. The ban is held for a couple of picks so the
new era enters the context, then released; a cooldown keeps it from firing every
pick.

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

WINDOW = 6
MIN_KNOWN = 4
HOLD = 2
MIN_CANDIDATES = 40


@dataclass
class State:
    pick: int = 0
    last_escape: int = -10**9
    center: float | None = None
    until: int = -1
    fired: bool = False


_states: dict[str, State] = {}


def state(station_id: str) -> State:
    return _states.setdefault(station_id, State())


def reset(station_id: str | None = None) -> None:
    if station_id is None:
        _states.clear()
    else:
        _states.pop(station_id, None)


def recent_pick_years(lib, picks, window: int = WINDOW) -> list[int]:
    """Effective years of the newest ``window`` picks, 0 when unknown."""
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
            out.append(0)
            continue
        out.append(penalties.effective_year(row))
    return out


def recent_years(lib, picks, window: int = WINDOW) -> list[int]:
    """Known effective years of the newest ``window`` picked tracks."""
    return [year for year in recent_pick_years(lib, picks, window) if year > 0]


def allowed_span(n: int, station_shape) -> int | None:
    """The year span a run of ``n`` picks may cover before it is an escape."""
    if n == 3:
        return 0
    if n == 4:
        return station_shape.escape_short
    if n == 6:
        return station_shape.escape_long
    return None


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
    # The floor is a third of the candidates, capped at 40, so a small station
    # still has room to escape without emptying the set.
    return max(1, min(MIN_CANDIDATES, len(rows) // 3))


def apply(lib, station, rows, recent, *, enabled: bool = True) -> list:
    """Filter ``rows`` to leave the current era when the year-escape trigger fires."""
    if not enabled or not rows:
        return rows
    st = state(station.id)
    station_shape = lib.caches.station_shape(station)
    now = st.pick
    st.pick += 1
    keep = _keep_at_least(rows)
    st.fired = False
    radii = sorted(
        {radius for radius in (station_shape.escape_radius, 8, 6, 4, 2)
         if radius <= station_shape.escape_radius}, reverse=True)

    # A ban that was set on a previous pick still has to be honoured.
    if now < st.until and st.center is not None:
        for radius in radii:
            out = _outside(rows, st.center, radius)
            if len(out) >= keep:
                return out
        out = _outside(rows, st.center, 2, include_unknown=True)
        return out if len(out) >= keep else rows

    if now - st.last_escape < station_shape.escape_cooldown:
        return rows

    years = recent_pick_years(lib, recent.picks)
    center = None
    for n in (3, 4, 6):
        span = allowed_span(n, station_shape)
        if span is None or len(years) < n:
            continue
        known = [year for year in years[-n:] if year > 0]
        if len(known) < min(n, MIN_KNOWN):
            continue
        if max(known) - min(known) <= span:
            center = float(statistics.median(known))
            break
    if center is None:
        return rows

    for radius in radii:
        out = _outside(rows, center, radius)
        if len(out) >= keep:
            st.last_escape = now
            st.center = center
            st.until = now + HOLD
            st.fired = True
            return out
    # Last resort: only now may an unknown-year row count as the escape.
    out = _outside(rows, center, 2, include_unknown=True)
    if len(out) >= keep:
        st.last_escape = now
        st.center = center
        st.until = now + HOLD
        st.fired = True
        return out
    return rows


def fired(station_id: str) -> bool:
    """Whether the last apply() set a new ban."""
    return state(station_id).fired


__all__ = ["HOLD", "MIN_CANDIDATES", "MIN_KNOWN", "WINDOW", "State",
           "allowed_span", "apply", "fired", "recent_pick_years", "recent_years",
           "reset", "state"]

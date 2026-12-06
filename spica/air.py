"""The one place a pick goes from the picker's head onto the station.

Every path that airs a pick — the background loop and an operator's forced pick —
touches the same four things: the mixer queue, the fallback rotation, the pick log and
the station's last-airing summary. They live here so the paths cannot drift.
"""

from __future__ import annotations

import time
from dataclasses import dataclass

from . import icecast, pool, presence, queue


@dataclass(frozen=True)
class Aired:
    ok: bool
    position: int = 0
    displaced: str = ""
    why: str = ""


LAST: dict[str, dict] = {}


def air_pick(st, pick, *, displace: bool = False, log=print) -> Aired:
    """Put `pick` on `st`, record it, and update the station's last-airing summary.

    Two ways to take the slot:
      - `displace`: an operator asked for this, so it goes next and the track that
        was waiting returns to the head of the pool.
      - neither: the background loop, which may wait for a free slot and never
        preempts one. A full slot is a refusal, not an airing.
    """
    uri = pick.track.uri
    line = pick.track.as_line()
    displaced = ""
    position = 0

    if displace:
        displaced = queue.replace(st, uri, line)
        if displaced:
            pool.rewind_to(st, displaced, log=log)
        else:
            pool.skip_past([st], pick.track.id, log=log)
    else:
        if not queue.push(st, uri, line):
            return Aired(False, why="one already waiting — pick dropped")
        pool.skip_past([st], pick.track.id, log=log)

    states = icecast.listen_states()
    listeners = icecast.total_listeners(states, st)
    queue.record_pick(
        st,
        pick.track.id,
        pick.track.title,
        pick.track.artist,
        pick.reason,
        presence=presence.reason(st.id, listeners),
        detail=pick.detail(),
    )
    LAST[st.id] = {
        "listeners": listeners,
        "pushed": time.time(),
        "queued": line,
        "why": pick.reason,
        "at": time.strftime("%H:%M:%S", time.gmtime()),
    }
    return Aired(True, position=position, displaced=displaced)

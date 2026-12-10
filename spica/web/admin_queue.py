"""What is on air and what the picker chose.

The pane answers the midnight question: why *this* track, right after *that* one.
Each row carries the picker's strategy, the reason it chose the track and any
variety penalties it applied.

Read-only and deliberately plain: the pick log is the record, this page is a
window onto it.
"""

from __future__ import annotations

import logging
from fastapi import APIRouter, Request, Depends
from fastapi.responses import HTMLResponse

from .. import auth
from .. import ledger
from .. import icecast
from .. import mixer
from .. import presence
from .. import store, subsonic
from ..queries import tracks as track_queries
from .shared import now_playing, templates, utc_display

log = logging.getLogger("radio")

router = APIRouter(dependencies=[Depends(auth.require_admin_page)])

# How many picks the pane shows. The log keeps more; this is what fits a screen.
ROWS = 100


def _next_track(station) -> dict:
    """The first waiting request, resolved back to a library row."""
    uris = mixer.pending_uris(station) or []
    track_id = subsonic.song_id(uris[0]) if uris else ""
    if not track_id:
        return {}
    rows = track_queries.tracks_by_ids(
        store.conn(), [track_id], "id, artist, title, album, year")
    if not rows:
        return {}
    row = rows[0]
    return {"artist": row["artist"] or "", "title": row["title"] or "",
            "album": row["album"] or "", "year": row["year"] or ""}


def _stations_view() -> list[dict]:
    states = icecast.listen_states()
    out = []
    for st in store.stations():
        live = icecast.live_mount(states, st)
        n = live[1].listeners if live else 0
        picks = []
        for entry in reversed(ledger.recent_picks(st, ROWS)):
            picks.append(
                {
                    "at": utc_display(entry.get("t", "")),
                    "t": entry.get("t", ""),
                    "id": entry.get("id", ""),
                    "title": entry.get("title", ""),
                    "artist": entry.get("artist", ""),
                    "year": entry.get("year", ""),
                    "why": entry.get("reason", ""),
                    "strategy": entry.get("strategy", ""),
                    "score": entry.get("score"),
                    "post": entry.get("post"),
                    "ceiling": entry.get("ceiling"),
                    "penalty_detail": entry.get("penalty_detail") or {},
                    "year_escape": bool(entry.get("year_escape")),
                    "artist_rank": entry.get("artist_rank"),
                    "penalties": entry.get("penalties") or [],
                    "top": entry.get("top") or [],
                }
            )
        out.append(
            {
                "station": st,
                "now": now_playing(st),
                "next": _next_track(st),
                "listeners": n,
                "present_reason": presence.reason(st.id, n),
                "picks": picks,
            }
        )
    return out


@router.get("/admin/queue", response_class=HTMLResponse)
def admin_queue(request: Request):
    views = _stations_view()
    wanted = (request.query_params.get("station") or "").strip()
    selected = next((v for v in views if v["station"].id == wanted), views[0] if views else None)
    return templates.TemplateResponse(
        request,
        "admin_queue.html",
        {"views": views, "view": selected, "rows": ROWS},
    )

"""What the queue is doing, and what the picker chose.

The pane answers the midnight question: why *this* track, right after *that* one.
Each row carries the picker's strategy, how much of the station had an embedding
and the winning score, beside what the station actually aired.

Read-only and deliberately plain: the pick log is the record, this page is a
window onto it.
"""

from __future__ import annotations

import logging
from datetime import datetime

from fastapi import APIRouter, Request, Depends
from fastapi.responses import HTMLResponse

from .. import auth
from .. import ledger
from .. import icecast
from .. import mixer
from .. import presence
from .. import queue
from .. import store
from .shared import LOCAL_TZ, now_playing, templates

log = logging.getLogger("radio")

router = APIRouter(dependencies=[Depends(auth.require_admin_page)])

# How many picks the pane shows. The log keeps more; this is what fits a screen.
ROWS = 100


def _local(iso: str) -> str:
    moment = ledger.parse_stamp(iso)
    if moment is None:
        return iso or ""
    return datetime.fromtimestamp(moment, tz=LOCAL_TZ).strftime("%Y-%m-%d %H:%M:%S")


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
                    "at": _local(entry.get("t", "")),
                    "title": entry.get("title", ""),
                    "artist": entry.get("artist", ""),
                    "why": entry.get("reason", ""),
                    "presence": entry.get("presence", ""),
                    "strategy": entry.get("strategy", ""),
                    "coverage": entry.get("coverage"),
                    "score": entry.get("score"),
                    "ceiling": entry.get("ceiling"),
                    "candidates": entry.get("candidates"),
                    "penalties": entry.get("penalties") or [],
                }
            )
        out.append(
            {
                "station": st,
                "now": now_playing(st),
                "listeners": n,
                "listening": presence.listening(st.id, n),
                "present_reason": presence.reason(st.id, n),
                "slot": queue.queued(st),
                "ahead": mixer.pending(st),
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

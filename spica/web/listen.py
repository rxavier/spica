"""The listener's page, its fragments, and the stream relay."""

from __future__ import annotations

import asyncio
import logging

import httpx

from .. import config
from .. import icecast
from .. import mixer
from .. import presence
from .. import queue
from .. import store
from fastapi import APIRouter, HTTPException, Request
from fastapi.responses import (
    HTMLResponse,
    JSONResponse,
    RedirectResponse,
    Response,
    StreamingResponse,
)

from .shared import (
    templates,
    station_or_404,
    now_playing,
    history_of,
    station_context,
    stream_states,
)

log = logging.getLogger("radio")

router = APIRouter()


@router.get("/", response_class=HTMLResponse)
async def index(request: Request):
    """One page: land on the first station, with every other one a click away."""
    first = store.stations()[0]
    return RedirectResponse(f"/s/{first.id}", status_code=303)


@router.get("/s/{station_id}", response_class=HTMLResponse)
async def station_page(request: Request, station_id: str):
    st = station_or_404(station_id)
    # station_context reads the ledger, the index and the mixer; as a sync call in an
    # async handler that is the whole event loop waiting, page poll and relay included.
    context = await asyncio.to_thread(station_context, st)
    return templates.TemplateResponse(request, "station.html", context)


@router.get("/s/{station_id}/body", response_class=HTMLResponse)
async def station_body(request: Request, station_id: str):
    """Just the station, for the bar at the top to swap without a page load."""
    st = station_or_404(station_id)
    context = await asyncio.to_thread(station_context, st)
    return templates.TemplateResponse(request, "_station_body.html", context)


@router.get("/s/{station_id}/live", response_class=HTMLResponse)
async def station_live(request: Request, station_id: str):
    """The now-playing block on its own — what the page polls every five seconds."""
    st = station_or_404(station_id)
    # One reading, and only what the fragment renders: the ledger has its own
    # endpoint; history and the request list are separate fragments.
    now = await asyncio.to_thread(now_playing, st)
    return templates.TemplateResponse(request, "_live.html", {"now": now})


@router.post("/s/{station_id}/hear", status_code=204)
async def hear(station_id: str):
    """The page saying it is still playing. Cheap, public, and the only honest signal
    that a browser has not just left a socket open."""
    station_or_404(station_id)
    presence.heard(station_id)
    return Response(status_code=204)


async def _relay(st, codec, request: Request):
    """Open one stream's mount if needed, then copy the bytes to the client.

    Mounts start closed, so a client that cannot run the page (Music Assistant,
    VLC, a car head unit) would otherwise get a 404. This makes the station behave
    like an ordinary always-on stream: the picker opens that one output, waits for
    Icecast, and relays it.
    """
    mount = st.mount_for(codec)
    await asyncio.to_thread(mixer.start, st, codec)
    for _ in range(40):
        # Somebody is waiting for a specific mount to appear, so this is the one
        # place worth reading Icecast out of turn — the shared snapshot is a couple
        # of seconds old by design.
        states = await asyncio.to_thread(icecast.refresh)
        if mount in states:
            break
        await asyncio.sleep(0.25)

    client = httpx.AsyncClient(timeout=None)
    upstream = await client.send(
        client.build_request("GET", f"{config.ICECAST_URL}{mount}"), stream=True
    )
    if upstream.status_code != 200:
        await upstream.aclose()
        await client.aclose()
        raise HTTPException(503, "stream not on air")

    token = presence.relay_open(st.id, request.headers.get("user-agent", ""))

    async def relay():
        try:
            async for chunk in upstream.aiter_raw():
                yield chunk
                presence.relay_tick(st.id, token)
        finally:
            presence.relay_close(st.id, token)
            await upstream.aclose()
            await client.aclose()

    icy = st.name if codec == st.stream_set[0] else f"{st.name} ({config.CODEC_LABEL[codec]})"
    return StreamingResponse(
        relay(),
        media_type=config.CODEC_MEDIA[codec],
        headers={
            "icy-name": icy,
            "cache-control": "no-store",
            "x-accel-buffering": "no",
            # A live stream has no beginning to seek to. Without this, Chrome
            # probes with Range requests and reconnects every twenty seconds.
            "accept-ranges": "none",
        },
    )


@router.get("/listen/{station_id}")
async def listen(station_id: str, request: Request):
    """The station's default stream, as a URL any player can hold."""
    st = station_or_404(station_id)
    return await _relay(st, st.stream_set[0], request)


@router.get("/listen/{station_id}/{codec}")
async def listen_stream(station_id: str, codec: str, request: Request):
    """A specific stream: /listen/alt/opus, /listen/alt/flac."""
    st = station_or_404(station_id)
    codec = codec.strip().lower()
    if not st.has_codec(codec):
        raise HTTPException(404, f"{st.name} does not publish {codec}")
    return await _relay(st, codec, request)


@router.post("/s/{station_id}/start")
async def station_start(station_id: str, stream: str = ""):
    st = station_or_404(station_id)
    chosen = stream.strip().lower() if stream else ""
    started = await asyncio.to_thread(mixer.start, st, chosen or None)
    return JSONResponse({"started": started, "codec": chosen or st.stream_set[0]})


@router.get("/s/{station_id}/state")
async def station_state(station_id: str, stream: str = ""):
    st = station_or_404(station_id)
    chosen = (stream or "").strip().lower() or st.stream_set[0]
    states = icecast.listen_states()
    if st.mount_for(chosen) not in states:
        # The player asks about a stream it has just asked the app to open, and it is
        # polling every 350 ms: give it a fresh answer rather than one from before
        # the mount existed.
        states = await asyncio.to_thread(icecast.refresh)
    live = icecast.live_mount(states, st)
    return JSONResponse(
        {
            "live": live is not None,
            "listeners": icecast.total_listeners(states, st),
            "stream": chosen,
            "stream_live": st.mount_for(chosen) in states,
            "streams": stream_states(st, states),
        }
    )


@router.get("/s/{station_id}/history", response_class=HTMLResponse)
async def station_history(request: Request, station_id: str):
    st = station_or_404(station_id)
    now = await asyncio.to_thread(now_playing, st)
    history = await asyncio.to_thread(history_of, st, 15, now)
    return templates.TemplateResponse(
        request,
        "_history.html",
        {"station": st, "history": history},
    )

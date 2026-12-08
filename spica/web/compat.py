"""A read-only, AzuraCast-shaped now-playing API.

Self-hosted web players and dashboards grew up around AzuraCast's
`/api/nowplaying/{station}` JSON. Spica is not AzuraCast, but the fields those
clients actually read are a small, honest subset of what `/status` already knows:
the song, its cover, the elapsed time, the listeners and the stream URL. This
module exposes that subset at the address they look for. Nothing here writes, and
`/status` remains Spica's own (and more complete) surface.

The one deliberate difference: `live.is_live` means "a live DJ is on air", which is
always false in Spica. "The station has a mount open" is `is_online`.
"""

from __future__ import annotations

import asyncio

from .. import config, icecast, store
from fastapi import APIRouter, Request
from fastapi.responses import JSONResponse

from .shared import (
    api_song,
    history_items,
    now_playing,
    now_timing,
    public_base,
    station_logo_url,
    station_or_404,
    station_stream_url,
    stream_states,
)

router = APIRouter()

# The fields AzuraCast puts on an entry in `now_playing`/`playing_next` and on each
# history row. Most are empty in Spica (no request queue, no streamer, no playlist
# chain), but a client written against the contract should find the key.
_NOW_PLAYING_SHAPE = {
    "playlist": "",
    "playlist_chain": None,
    "playlist_source": None,
    "streamer": "",
    "is_request": False,
}


def _mounts(st, states: dict, base: str) -> list[dict]:
    out: list[dict] = []
    for index, row in enumerate(stream_states(st, states)):
        codec = row["codec"]
        out.append(
            {
                "id": index,
                "name": codec.upper(),
                "path": st.mount_for(codec),
                "url": station_stream_url(base, st, codec),
                "is_default": codec == st.stream_set[0],
                "bitrate": config.CODEC_BITRATE.get(codec, 0),
                "format": codec,
                "listeners": row["listeners"],
            }
        )
    return out


def _history_row(row: dict, base: str) -> dict:
    return {
        **_NOW_PLAYING_SHAPE,
        "sh_id": 0,
        "song": api_song(row, base),
        "played_at": int(row["played_at"]) if row.get("played_at") else None,
        "duration": int(row.get("duration") or 0),
    }


def _station(st, states: dict, base: str) -> dict:
    now = now_playing(st, states)
    timing = now_timing(st, now)
    history = history_items(
        st, 10,
        current_track_id=now.get("track_id", ""),
        current_started=timing["started_epoch"],
    )
    # now_playing already read the mixer; do not pay for a second telnet round trip.
    queued = now.get("queued_track")
    listeners = icecast.total_listeners(states, st)
    on_air = icecast.live_mount(states, st) is not None

    current = api_song(
        {
            "id": now.get("track_id", ""),
            "artist": now.get("artist", ""),
            "title": now.get("song", ""),
            "album": now.get("album", ""),
            "album_id": now.get("album_id", ""),
            "duration": timing["duration"],
        },
        base,
    )
    following = api_song(queued, base) if queued else None
    elapsed = timing["elapsed"]
    duration = timing["duration"]
    remaining = duration - elapsed if duration and elapsed is not None else None

    return {
        "station": {
            "id": st.id,
            "name": st.name,
            "shortcode": st.id,
            "description": st.tagline,
            "genres": list(st.advertised_genres),
            "language": st.language,
            "country": st.country,
            "url": f"{base}/s/{st.id}",
            "listen_url": station_stream_url(base, st),
            "public_player_url": f"{base}/s/{st.id}",
            "playlist_pls_url": f"{base}/{st.id}.pls",
            "playlist_m3u_url": f"{base}/{st.id}.m3u",
            "logo": station_logo_url(base, st),
            # The station page is public even when directories are opted out of.
            # Indexing is a streaminfo.json decision, not a listing decision.
            "is_public": True,
            "mounts": _mounts(st, states, base),
            "hls_url": None,
            "hls_enabled": False,
        },
        "listeners": {"current": listeners, "unique": listeners, "total": listeners},
        "live": {
            # No DJ stream: "on air" is `is_online`, not this.
            "is_live": False,
            "streamer_name": "",
            "broadcast_start": None,
            "art": None,
        },
        "now_playing": {
            **_NOW_PLAYING_SHAPE,
            "sh_id": 0,
            "song": current,
            "elapsed": elapsed,
            "duration": duration,
            "remaining": remaining,
            "played_at": timing["started_epoch"],
            "is_live": False,
        },
        "playing_next": (
            {
                **_NOW_PLAYING_SHAPE,
                "sh_id": 0,
                "song": following,
                "elapsed": 0,
                "duration": following["duration"],
            }
            if following
            else None
        ),
        "song_history": [_history_row(row, base) for row in history],
        "is_online": on_air,
    }


@router.get("/api/nowplaying")
async def nowplaying_all(request: Request):
    """Every station, in the shape an AzuraCast client expects."""
    states = icecast.listen_states()
    base = public_base(request)
    payloads = await asyncio.gather(
        *[asyncio.to_thread(_station, st, states, base) for st in store.stations()]
    )
    return JSONResponse(list(payloads), headers={"cache-control": "no-store"})


@router.get("/api/nowplaying/{station_id}")
async def nowplaying_station(request: Request, station_id: str):
    st = station_or_404(station_id)
    states = icecast.listen_states()
    payload = await asyncio.to_thread(_station, st, states, public_base(request))
    return JSONResponse(payload, headers={"cache-control": "no-store"})

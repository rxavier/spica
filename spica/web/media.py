"""Playlists, station logos and cover art."""

from __future__ import annotations

import hashlib
import time
import xml.sax.saxutils as saxutils
from pathlib import Path

from .. import config
from .. import store
from .. import subsonic
from fastapi import APIRouter, HTTPException, Request
from fastapi.responses import (
    FileResponse,
    RedirectResponse,
    Response,
)

from .shared import (
    PACKAGE,
    COVER_SIZE,
    ALBUM_ID,
    ART_DIR,
    public_base,
    station_logo_url,
    station_or_404,
    station_stream_url,
)

router = APIRouter()


PLACEHOLDER_MD5 = "83d193cefca2810f217cffd533241508"

# How long "this album has no cover" is believed. Long enough to save a round trip on
# every page load, short enough that one bad minute cannot cost an album its artwork
# for good — which is what a marker with no expiry did.
MISSING_TTL_S = 3600


def _one_line(value: str) -> str:
    """Playlist fields are one line; a newline would end the entry."""
    return " ".join(str(value or "").split())


def _m3u(base: str, stations: list, *, extended: bool) -> Response:
    """An M3U in two shapes, because players disagree about attributes.

    The extended form is what Kodi's PVR IPTV Simple Client reads: `tvg-logo` for
    the channel picture, `group-title` for the group and `radio="true"` so the
    channel is treated as radio. Some players read only the plain
    `#EXTINF:-1,Name` form, so the single-station file stays in that simple shape:
    importing it gives the station a real name instead of the URL.
    """
    lines = ["#EXTM3U"]
    for st in stations:
        name = _one_line(st.name).replace('"', "")
        if extended:
            group = _one_line(st.advertised_genres[0] if st.advertised_genres else "Spica")
            group = group.replace('"', "")
            lines.append(
                f'#EXTINF:-1 tvg-id="{st.id}" tvg-name="{name}" '
                f'tvg-logo="{station_logo_url(base, st)}" group-title="{group}" '
                f"radio=\"true\",{name}"
            )
        else:
            lines.append(f"#EXTINF:-1,{name}")
        lines.append(station_stream_url(base, st))
    return Response(
        "\n".join(lines) + "\n",
        media_type="audio/x-mpegurl",
        headers={"cache-control": "public, max-age=60"},
    )


def _pls(base: str, station) -> Response:
    """A one-station PLS: `Title1`/`File1` are the fields every PLS reader knows."""
    name = _one_line(station.name)
    body = "\n".join(
        [
            "[playlist]",
            "Version=2",
            "NumberOfEntries=1",
            f"File1={station_stream_url(base, station)}",
            f"Title1={name}",
            "Length1=-1",
        ]
    )
    return Response(
        body + "\n",
        media_type="audio/x-scpls",
        headers={"cache-control": "public, max-age=60"},
    )


def _xspf(base: str, stations: list) -> Response:
    """XSPF carries a title, an image and a homepage, so some players prefer it."""
    tracks = []
    for st in stations:
        title = saxutils.escape(_one_line(st.name))
        image = saxutils.escape(station_logo_url(base, st))
        info = saxutils.escape(f"{base}/s/{st.id}")
        annotation = (
            f"<annotation>{saxutils.escape(_one_line(st.tagline))}</annotation>"
            if st.tagline
            else ""
        )
        tracks.append(
            "<track>"
            f"<location>{saxutils.escape(station_stream_url(base, st))}</location>"
            f"<title>{title}</title>"
            f"<image>{image}</image>"
            f"<info>{info}</info>"
            f"{annotation}"
            "</track>"
        )
    body = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<playlist version="1" xmlns="http://xspf.org/ns/0/">\n'
        "<title>Spica</title>\n"
        f"<trackList>{''.join(tracks)}</trackList>\n"
        "</playlist>\n"
    )
    return Response(
        body,
        media_type="application/xspf+xml",
        headers={"cache-control": "public, max-age=60"},
    )


@router.get("/stations.m3u")
def all_playlist(request: Request):
    """Every station in one playlist, with logos and groups, for Kodi/IPTV."""
    return _m3u(public_base(request), store.stations(), extended=True)


@router.get("/{station_id}.m3u")
def station_playlist(station_id: str, request: Request):
    """One station, in the plain shape simple players can name."""
    st = station_or_404(station_id)
    return _m3u(public_base(request), [st], extended=False)


@router.get("/{station_id}.pls")
def station_playlist_pls(station_id: str, request: Request):
    """One station as PLS, for players that read `Title1`/`File1`."""
    st = station_or_404(station_id)
    return _pls(public_base(request), st)


@router.get("/stations.xspf")
def all_playlist_xspf(request: Request):
    return _xspf(public_base(request), store.stations())


@router.get("/{station_id}.xspf")
def station_playlist_xspf(station_id: str, request: Request):
    st = station_or_404(station_id)
    return _xspf(public_base(request), [st])


def _image_type(path: Path) -> str:
    return {
        ".png": "image/png",
        ".jpg": "image/jpeg",
        ".jpeg": "image/jpeg",
        ".webp": "image/webp",
    }.get(path.suffix.lower(), "image/png")


@router.get("/logo/{station_id}.png")
def station_logo(station_id: str):
    """The station's own picture, for anything that wants one.

    A station may carry an uploaded image (stored under the config directory) or an
    absolute URL to one it hosts elsewhere. Without either, it answers with the
    Spica mark, so the URL is always valid and a directory never sees a broken icon.
    """
    st = station_or_404(station_id)
    logo = (st.logo or "").strip()
    if logo.startswith(("http://", "https://")):
        return RedirectResponse(logo, status_code=302)
    if logo:
        target = (config.CONFIG_DIR / logo).resolve()
        root = config.CONFIG_DIR.resolve()
        if target.is_relative_to(root) and target.is_file():
            return FileResponse(
                target,
                media_type=_image_type(target),
                headers={"cache-control": "public, max-age=300"},
            )
    return FileResponse(
        PACKAGE / "static" / "logo-300.png",
        media_type="image/png",
        headers={"cache-control": "public, max-age=86400"},
    )


@router.get("/art/{album_id}")
def art(album_id: str, size: int | None = None):
    """Cover art, cached on disk: the browser never holds API credentials.

    `size` exists because the hero and a 38-pixel ledger thumbnail were both asking
    Navidrome for 600-pixel originals — fifteen of those on one page is megabytes of
    JPEG to draw a column of stamps. Each size is cached separately.

    A plain `def` on purpose: the fetch is blocking urllib with a timeout, and inside
    an `async def` handler that stalls the event loop for every other request,
    including the now-playing poll and the stream relay. FastAPI runs a sync handler
    in its threadpool instead.
    """
    if not ALBUM_ID.match(album_id):
        raise HTTPException(404, "no cover")
    px = COVER_SIZE if size is None else max(32, min(int(size), COVER_SIZE))

    ART_DIR.mkdir(parents=True, exist_ok=True)
    cached = ART_DIR / f"{album_id}-{px}.jpg"
    if cached.exists() and cached.stat().st_size > 0:
        data = cached.read_bytes()
        # An older build could cache a Subsonic error document here as if it were
        # the image. Drop it and fetch again instead of serving the error for ever.
        if not data.lstrip().startswith(b"{"):
            return Response(data, media_type="image/jpeg",
                            headers={"cache-control": "public, max-age=300"})
        try:
            cached.unlink()
        except OSError:
            pass

    # An album without art would otherwise go back to Navidrome on every poll, and
    # each of those is a blocking round trip. One marker covers every size.
    missing = ART_DIR / f"{album_id}.none"
    if missing.exists():
        # A marker says "Navidrome had nothing for this album" — but it can also be
        # the ghost of one bad afternoon, and a marker never aged out, so an album
        # that was briefly unreachable lost its artwork for good. Ask again after an
        # hour; a real "no cover" simply writes the marker back below.
        try:
            stale = time.time() - missing.stat().st_mtime > MISSING_TTL_S
        except OSError:
            stale = True
        if not stale:
            raise HTTPException(404, "no cover", headers={"cache-control": "public, max-age=86400"})
        try:
            missing.unlink()
        except OSError:
            pass

    cover = store.cover_for(album_id)
    try:
        data = subsonic.cover_art(cover, size=px)
        if not data:
            data = subsonic.cover_art(cover, size=px)  # one retry: a blip is not a missing cover
    except subsonic.CoverUnavailable:
        # Not the same thing as "this album has no cover": writing the marker here
        # made a Navidrome hiccup a 404 that lasted until someone deleted a file.
        raise HTTPException(503, "cover art unavailable", headers={"retry-after": "30"})
    if not data or hashlib.md5(data).hexdigest() == PLACEHOLDER_MD5:
        try:
            missing.write_bytes(b"")
        except OSError:
            pass
        raise HTTPException(404, "no cover", headers={"cache-control": "public, max-age=86400"})
    cached.write_bytes(data)
    try:
        missing.unlink()
    except OSError:
        pass
    return Response(data, media_type="image/jpeg", headers={"cache-control": "public, max-age=300"})

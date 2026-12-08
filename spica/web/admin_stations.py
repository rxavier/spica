"""The station rack: add, rename, delete, and each station's rules."""

from __future__ import annotations

import asyncio
from collections import Counter
from urllib.parse import quote

from .. import config
from .. import navidrome
from .. import pool
from .. import rules
from .. import store
from .. import auth
from ..queries import labels as label_queries
from ..queries import tracks as track_queries
from fastapi import APIRouter, Form, HTTPException, Request, Depends
from fastapi.responses import (
    HTMLResponse,
    RedirectResponse,
)

from .shared import (
    templates,
    station_or_404,
    pool_preview,
    write_stations,
    _raw_stations,
    _slug,
    _move_state,
    _apply_station_script,
    known_labels,
    _int_or_none,
)

router = APIRouter(dependencies=[Depends(auth.require_admin_page)])

STATION_ARTISTS_PER_PAGE = 30


def _station_artist_page(conn, station, q: str = "", page: int = 1) -> dict:
    """One page of every artist the station's saved rules can play."""
    q = (q or "").strip()[:80]
    rows = rules.rows_for_station(conn, station)
    counts = Counter((row["album_artist"] or row["artist"] or "?") for row in rows)
    if q:
        folded = navidrome.name_key(q)
        counts = Counter({
            name: n for name, n in counts.items()
            if folded in navidrome.name_key(name)
        })
    ordered = sorted(counts.items(), key=lambda item: (-item[1], item[0].casefold()))
    total = len(ordered)
    pages = max(1, (total + STATION_ARTISTS_PER_PAGE - 1) // STATION_ARTISTS_PER_PAGE)
    page = max(1, min(int(page or 1), pages))
    start = (page - 1) * STATION_ARTISTS_PER_PAGE
    items = [
        {"name": name, "tracks": n}
        for name, n in ordered[start:start + STATION_ARTISTS_PER_PAGE]
    ]
    return {
        "station_id": station.id,
        "items": items,
        "page": page,
        "pages": pages,
        "q": q,
        "total": total,
    }


@router.get("/admin/stations/{station_id}/artists", response_class=HTMLResponse)
async def admin_station_artists(request: Request, station_id: str, q: str = "", page: int = 1):
    station = station_or_404(station_id)
    context = await asyncio.to_thread(_station_artist_page, store.conn(), station, q, page)
    return templates.TemplateResponse(
        request,
        "_station_artists.html",
        context,
    )


@router.get("/admin/stations", response_class=HTMLResponse)
async def admin_stations(request: Request):
    items = await asyncio.to_thread(_raw_stations)
    return templates.TemplateResponse(
        request, "admin_stations.html",
        {"items": items, "stations": store.stations()},
    )


def _station_form_context(item: dict, station) -> dict:
    # Most-used first: the genre you want is nearly always near the top, and the
    # counts say how much a station is about to gain.
    labels = [(row["label"], row["c"]) for row in label_queries.counts_by_tracks(store.conn())]
    # The two dropdowns list the record's artists, most recorded first. Any name
    # already selected is kept even if the index no longer has it under that
    # spelling, so saving the form does not silently drop a rule.
    artists = [row["artist"] for row in track_queries.record_artist_counts(store.conn())]
    chosen = set(item.get("include_artists") or ()) | set(item.get("exclude_artists") or ())
    have = set(artists)
    artists.extend(sorted(chosen - have, key=str.casefold))
    return {
        "item": item,
        "station": station,
        "preview": pool_preview(station),
        "all_labels": labels,
        "all_artists": artists,
        "station_artists_page": _station_artist_page(store.conn(), station),
        "codecs": config.CODECS,
        "labels": config.CODEC_LABEL,
        "extensions": config.CODEC_EXT,
    }


@router.get("/admin/stations/{station_id}", response_class=HTMLResponse)
async def admin_station_form(request: Request, station_id: str):
    items = await asyncio.to_thread(
        lambda: {item.get("id"): item for item in _raw_stations()}
    )
    item = items.get(station_id)
    if item is None:
        raise HTTPException(404, "no such station")
    station = station_or_404(station_id)
    context = await asyncio.to_thread(_station_form_context, item, station)
    return templates.TemplateResponse(
        request,
        "admin_station.html",
        context,
    )


def _rename_station(raw: list[dict], station_id: str, new_id: str):
    """Apply a requested rename. Returns (rack, id, note, error)."""
    wanted_id = _slug(new_id) or station_id
    if wanted_id == station_id:
        return raw, station_id, "", ""
    if any(item.get("id") == wanted_id for item in raw):
        return raw, station_id, "", f"There is already a station called “{wanted_id}”. Nothing was saved."
    moved = _move_state(station_id, wanted_id)
    raw = [
        {**item, "id": wanted_id} if item.get("id") == station_id else item for item in raw
    ]
    note = (" Moved " + ", ".join(moved) + ".") if moved else ""
    return raw, wanted_id, note, ""


def _pick_mode(value: str) -> str:
    return value if value in ("topk", "argmax") else "topk"


def _pick_k(value: str) -> int:
    number = _int_or_none(value)
    return (number if number is not None and 1 <= number <= 500
            else config.DEFAULT_PICK_K)


def _pick_temperature(value: str) -> float:
    try:
        number = float(value)
    except (TypeError, ValueError):
        return config.DEFAULT_PICK_TEMPERATURE
    return min(5.0, max(0.05, number))


def _flag(value: str) -> bool:
    return str(value).strip().lower() not in ("", "0", "false", "no", "off")


def _durations(minimum: str, maximum: str) -> tuple[int | None, int | None]:
    low, high = _int_or_none(minimum), _int_or_none(maximum)
    if low is not None and low < 0:
        low = None
    if high is not None and high < 0:
        high = None
    if low is not None and high is not None and low > high:
        low, high = high, low
    return low, high


def _percentile_band(minimum: str, maximum: str) -> tuple[int | None, int | None]:
    low, high = _int_or_none(minimum), _int_or_none(maximum)
    low = None if low is None else min(100, max(0, low))
    high = None if high is None else min(100, max(0, high))
    if low is not None and high is not None and low > high:
        low, high = high, low
    return low, high


def _apply_form(item: dict, station_id: str, *, name: str,
                genres: list[str], exclude_genres: list[str],
                include_artists: list[str], exclude_artists: list[str],
                pick_mode: str, pick_k: str, pick_temperature: str, always_pick: str,
                penalize_genre: str, penalize_year: str, penalize_artist: str,
                exclude_instrumental: str, penalize_transition: str,
                year_from: str, year_to: str, min_duration: str, max_duration: str,
                min_popularity: str, max_popularity: str,
                stream_codec: list[str]) -> bool:
    """Write the form onto one station. True when its stream set changed."""
    # Checkboxes: whatever arrived, in the canonical order, and never nothing.
    wanted_streams = config.parse_codecs(stream_codec) or config.DEFAULT_CODECS
    before = config.parse_codecs(item.get("streams"))
    duration_min, duration_max = _durations(min_duration, max_duration)
    popularity_min, popularity_max = _percentile_band(min_popularity, max_popularity)
    item.pop("description", None)
    item.pop("popularity", None)
    item.update(
        {
            "streams": list(wanted_streams),
            "name": name.strip() or station_id,
            "include_genres": known_labels(genres),
            "exclude_genres": known_labels(exclude_genres),
            "include_artists": [a.strip() for a in include_artists if a.strip()],
            "exclude_artists": [a.strip() for a in exclude_artists if a.strip()],
            "pick_mode": _pick_mode(pick_mode),
            "pick_k": _pick_k(pick_k),
            "pick_temperature": _pick_temperature(pick_temperature),
            "always_pick": _flag(always_pick),
            "penalize_genre": _flag(penalize_genre),
            "penalize_year": _flag(penalize_year),
            "penalize_artist": _flag(penalize_artist),
            "exclude_instrumental": _flag(exclude_instrumental),
            "penalize_transition": _flag(penalize_transition),
            "year_from": _int_or_none(year_from),
            "year_to": _int_or_none(year_to),
            "min_duration": duration_min,
            "max_duration": duration_max,
            "min_popularity": popularity_min,
            "max_popularity": popularity_max,
        }
    )
    return before != wanted_streams


def _rebuild_pools() -> dict[str, int]:
    return pool.write_pools(store.conn(), store.reload_stations())


@router.post("/admin/stations/{station_id}", response_class=HTMLResponse)
async def admin_station_save(
    request: Request,
    station_id: str,
    name: str = Form(...),
    genres: list[str] = Form(default=[]),
    exclude_genres: list[str] = Form(default=[]),
    include_artists: list[str] = Form(default=[]),
    exclude_artists: list[str] = Form(default=[]),
    pick_mode: str = Form("topk"),
    pick_k: str = Form("16"),
    pick_temperature: str = Form("0.5"),
    always_pick: str = Form(""),
    penalize_genre: str = Form(""),
    penalize_year: str = Form(""),
    penalize_artist: str = Form(""),
    exclude_instrumental: str = Form(""),
    penalize_transition: str = Form(""),
    year_from: str = Form(""),
    year_to: str = Form(""),
    min_duration: str = Form(""),
    max_duration: str = Form(""),
    min_popularity: str = Form(""),
    max_popularity: str = Form(""),
    new_id: str = Form(""),
    stream_codec: list[str] = Form(default=[]),
):
    original_id = station_id
    raw, station_id, note, error = _rename_station(_raw_stations(), station_id, new_id)
    if error:
        return templates.TemplateResponse(
            request, "_saved.html", {"message": error, "station_id": original_id}
        )
    streams_changed = False
    for item in raw:
        if item.get("id") == station_id:
            streams_changed = _apply_form(
                item, station_id,
                name=name, genres=genres,
                exclude_genres=exclude_genres, include_artists=include_artists,
                exclude_artists=exclude_artists, pick_mode=pick_mode,
                pick_k=pick_k, pick_temperature=pick_temperature,
                always_pick=always_pick,
                penalize_genre=penalize_genre, penalize_year=penalize_year,
                penalize_artist=penalize_artist,
                exclude_instrumental=exclude_instrumental,
                penalize_transition=penalize_transition,
                year_from=year_from, year_to=year_to,
                min_duration=min_duration, max_duration=max_duration,
                min_popularity=min_popularity, max_popularity=max_popularity,
                stream_codec=stream_codec,
            )
            break
    write_stations(raw)

    counts = await asyncio.to_thread(_rebuild_pools)
    if note or streams_changed:
        # A new or changed stream is a new Liquidsoap output, so the mixer has to
        # come back with a regenerated script.
        note += " " + await asyncio.to_thread(_apply_station_script)
    message = f"Saved. Rotation: {counts.get(station_id, 0)} tracks.{note}"
    response = templates.TemplateResponse(
        request, "_saved.html", {"message": message, "station_id": station_id}
    )
    if station_id != original_id:
        # The form on screen still posts the previous id, and holds it in `new_id`,
        # so the next save would quietly write nothing or rename it back. Land the
        # page on the new id and let it flash what happened.
        response.headers["HX-Redirect"] = f"/admin/stations/{station_id}?saved={quote(message)}"
    return response


@router.post("/admin/new-station", response_class=HTMLResponse)
async def admin_station_create(
    request: Request,
    name: str = Form(...),
    new_id: str = Form(""),
):
    """Add a station. It needs a new spica.liq, so the mixer is restarted."""
    raw = _raw_stations()
    station_id = _slug(new_id) or _slug(name)
    if not station_id:
        # These two forms are plain HTML posts, not htmx: a fragment here would be
        # the whole page the browser lands on, so the answer is the list with a flash.
        return RedirectResponse(
            "/admin/stations?error=" + quote("A station needs an id: letters, digits and dashes."),
            status_code=303,
        )
    if any(item.get("id") == station_id for item in raw):
        return RedirectResponse(
            "/admin/stations?error=" + quote(f"“{station_id}” already exists."), status_code=303
        )
    raw.append(
        {
            "id": station_id,
            "name": name.strip() or station_id,
            "include_genres": [],
            "exclude_genres": [],
            "include_artists": [],
            "exclude_artists": [],
            "pick_mode": "topk",
            "pick_k": config.DEFAULT_PICK_K,
            "pick_temperature": config.DEFAULT_PICK_TEMPERATURE,
            "always_pick": True,
            "penalize_genre": False,
            "penalize_year": True,
            "penalize_artist": True,
            "exclude_instrumental": False,
            "penalize_transition": False,
            "year_from": None,
            "year_to": None,
            "min_duration": None,
            "max_duration": None,
            "min_popularity": None,
            "max_popularity": None,
        }
    )
    write_stations(raw)

    await asyncio.to_thread(_rebuild_pools)
    await asyncio.to_thread(_apply_station_script)
    return RedirectResponse(f"/admin/stations/{station_id}?made=1", status_code=303)


@router.post("/admin/stations/{station_id}/delete", response_class=HTMLResponse)
async def admin_station_delete(request: Request, station_id: str):
    """Remove a station. Its history stays on disk, so re-creating the id brings it back."""
    raw = [item for item in _raw_stations() if item.get("id") != station_id]
    if len(raw) == len(_raw_stations()):
        return RedirectResponse(
            "/admin/stations?error=" + quote("No such station."), status_code=303
        )
    if not raw:
        return RedirectResponse(
            f"/admin/stations/{station_id}?error="
            + quote("The last station cannot be deleted — the site needs one to land on."),
            status_code=303,
        )
    write_stations(raw)
    # The pool is derived, so it goes with the station; the history is not, so it
    # stays — re-creating the same id picks the ledger back up.
    for stray in (config.STATE_DIR / "pools" / f"{station_id}.m3u",
                  config.STATE_DIR / "queue" / f"{station_id}.txt"):
        stray.unlink(missing_ok=True)
    await asyncio.to_thread(_rebuild_pools)
    await asyncio.to_thread(_apply_station_script)
    return RedirectResponse(f"/admin/stations?deleted={station_id}", status_code=303)

"""The station rack: add, rename, delete, and each station's line-up."""

from __future__ import annotations

import asyncio
import hashlib
from pathlib import Path
from urllib.parse import quote

from .. import config
from .. import pool
from .. import rules
from .. import store
from .. import auth
from ..queries import tracks as track_queries
from fastapi import APIRouter, HTTPException, Request, Depends
from fastapi.responses import (
    HTMLResponse,
    RedirectResponse,
)
from starlette.datastructures import UploadFile

from . import station_library
from .shared import (
    templates,
    station_or_404,
    public_base,
    write_stations,
    _raw_stations,
    _slug,
    _move_state,
    _apply_station_script,
)

router = APIRouter(dependencies=[Depends(auth.require_admin_page)])

# A station picture is small. Two megabytes is generous for a 600–1200 px PNG and
# small enough that an accidental 40 MB photo does not land in the config directory.
MAX_LOGO_BYTES = 2 * 1024 * 1024


def _raw_item(station_id: str) -> dict | None:
    for item in _raw_stations():
        if item.get("id") == station_id:
            return item
    return None


def _image_ext(data: bytes) -> str:
    """The extension for a real image, from its magic bytes rather than its name."""
    if data.startswith(b"\x89PNG\r\n\x1a\n"):
        return "png"
    if data.startswith(b"\xff\xd8\xff"):
        return "jpg"
    if len(data) >= 12 and data[:4] == b"RIFF" and data[8:12] == b"WEBP":
        return "webp"
    return ""


def _write_logo(path: Path, data: bytes) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_bytes(data)
    tmp.replace(path)


def _prune_logos(raw: list[dict]) -> None:
    """Delete uploaded pictures no station references any more."""
    root = config.CONFIG_DIR / "logos"
    if not root.is_dir():
        return
    keep = {str(item.get("logo") or "") for item in raw}
    for path in root.iterdir():
        if path.suffix == ".tmp":
            continue
        if path.is_file() and f"logos/{path.name}" not in keep:
            try:
                path.unlink()
            except OSError:
                pass


def _library_context(item: dict, station, params) -> dict:
    sets = station_library.parse_sets(item)
    item = station_library.item_with_sets(item, sets)
    params = station_library.seed_saved_cuts(item, params)
    library = station_library.build(store.conn(), item, params, sets=sets)
    return {
        "item": item,
        "station": station,
        "lineup": station_library.lineup_summary(sets),
        "library": library,
    }


@router.get("/admin/stations/{station_id}/library", response_class=HTMLResponse)
async def admin_station_library(request: Request, station_id: str):
    """The table fragment, with query-string filters for a bookmarkable first view."""
    item = _raw_item(station_id)
    if item is None:
        raise HTTPException(404, "no such station")
    station = station_or_404(station_id)
    context = await asyncio.to_thread(
        _library_context, item, station, request.query_params
    )
    return templates.TemplateResponse(request, "_station_library.html", context)


@router.get("/admin/stations", response_class=HTMLResponse)
async def admin_stations(request: Request):
    items = await asyncio.to_thread(_raw_stations)
    return templates.TemplateResponse(
        request, "admin_stations.html",
        {"items": items, "stations": store.stations()},
    )


def _station_form_context(item: dict, station, params) -> dict:
    sets = station_library.parse_sets(item)
    item = station_library.item_with_sets(item, sets)
    item = {**item, "tags": list(config.parse_tags(item.get("tags")))}
    params = station_library.seed_saved_cuts(item, params)
    library = station_library.build(store.conn(), item, params, sets=sets)
    return {
        "item": item,
        "station": station,
        "lineup": station_library.lineup_summary(sets),
        "library": library,
        "codecs": config.CODECS,
        "labels": config.CODEC_LABEL,
        "extensions": config.CODEC_EXT,
    }


@router.get("/admin/stations/{station_id}", response_class=HTMLResponse)
async def admin_station_form(request: Request, station_id: str):
    item = await asyncio.to_thread(_raw_item, station_id)
    if item is None:
        raise HTTPException(404, "no such station")
    station = station_or_404(station_id)
    context = await asyncio.to_thread(
        _station_form_context, item, station, request.query_params
    )
    context["base"] = public_base(request)
    context["logo_tag"] = (
        (item.get("logo") or "").rsplit("/", 1)[-1].split(".", 1)[0] or "brand"
    )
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


def _int_or_none(value: str) -> int | None:
    value = (value or "").strip()
    return int(value) if value.lstrip("-").isdigit() else None


def _apply_form(item: dict, station_id: str, *, name: str,
                tagline: str, tags: str, language: str, country: str,
                sets: dict[str, list[str]], cuts: dict, pick_mode: str, pick_k: str,
                pick_temperature: str, always_pick: str,
                penalize_genre: str, penalize_year: str, penalize_artist: str,
                penalize_transition: str, stream_codec: list[str]) -> bool:
    """Write the form onto one station. True when the mixer script must be rebuilt.

    The name, tagline and tags are sent to Icecast at connect time, so a change
    to any of them only reaches players after the mixer reconnects. Language and
    country are read live from stations.json by streaminfo.json, so they do not cost
    a restart.
    """
    wanted_streams = config.parse_codecs(stream_codec) or config.DEFAULT_CODECS
    before_streams = config.parse_codecs(item.get("streams"))
    before_script = (
        str(item.get("name") or ""),
        str(item.get("tagline") or ""),
        config.parse_tags(item.get("tags")),
    )
    # Old rules are deliberately dropped: the line-up is the source of truth now.
    for legacy in (
        "description", "popularity", "include_genres", "exclude_genres",
        "year_from", "year_to", "min_duration", "max_duration",
        "min_popularity", "max_popularity", "exclude_instrumental", "tag_cuts",
    ):
        item.pop(legacy, None)
    clean_name = name.strip() or station_id
    clean_tagline = tagline.strip()
    clean_tags = list(config.parse_tags(tags))
    item.update(
        {
            "streams": list(wanted_streams),
            "name": clean_name,
            "tagline": clean_tagline,
            "tags": clean_tags,
            "language": language.strip(),
            "country": country.strip().upper(),
            **{field: list(sets.get(field, [])) for field in station_library.SET_FIELDS},
            **cuts,
            "pick_mode": _pick_mode(pick_mode),
            "pick_k": _pick_k(pick_k),
            "pick_temperature": _pick_temperature(pick_temperature),
            "always_pick": _flag(always_pick),
            "penalize_genre": _flag(penalize_genre),
            "penalize_year": _flag(penalize_year),
            "penalize_artist": _flag(penalize_artist),
            "penalize_transition": _flag(penalize_transition),
        }
    )
    after_script = (clean_name, clean_tagline, config.parse_tags(clean_tags))
    return before_streams != wanted_streams or before_script != after_script


def _rebuild_pools() -> dict[str, int]:
    return pool.write_pools(store.conn(), store.reload_stations())


@router.post("/admin/stations/{station_id}/library", response_class=HTMLResponse)
async def admin_station_library_action(request: Request, station_id: str):
    """Apply a row or bulk action to the draft line-up and re-render the table.

    Nothing is written here: the page's Save button commits the hidden inputs that
    the OOB fragment carries back.
    """
    item = _raw_item(station_id)
    if item is None:
        raise HTTPException(404, "no such station")
    station = station_or_404(station_id)
    form = await request.form()
    action = str(form.get("action") or "")
    if action:
        item = await asyncio.to_thread(
            station_library.apply_action, store.conn(), item, form
        )
    sets = station_library.parse_sets(item)
    item = station_library.item_with_sets(item, sets)
    context = await asyncio.to_thread(
        lambda: {
            "library": station_library.build(store.conn(), item, form, sets=sets),
            "item": item,
            "station": station,
            "lineup": station_library.lineup_summary(sets),
            "oob": True,
        }
    )
    return templates.TemplateResponse(request, "_station_library.html", context)


@router.post("/admin/stations/{station_id}", response_class=HTMLResponse)
async def admin_station_save(request: Request, station_id: str):
    original_id = station_id
    form = await request.form()
    sets = station_library.parse_sets(form)
    name = str(form.get("name") or "")
    tagline = str(form.get("tagline") or "")
    tags = str(form.get("tags") or "")
    language = str(form.get("language") or "")
    country = str(form.get("country") or "")
    new_id = str(form.get("new_id") or "")
    stream_codec = [str(codec) for codec in form.getlist("stream_codec")]

    base = _raw_item(station_id)
    if base is None:
        raise HTTPException(404, "no such station")

    # The active range filters are the station's saved hard cuts. build() already
    # knows the library's own bounds, so it is the one place that decides which
    # sides are real cut values and which are simply the full range.
    cut_context = await asyncio.to_thread(
        lambda: station_library.build(
            store.conn(),
            station_library.item_with_sets(base, sets),
            form,
            sets=sets,
        )
    )
    def cut_side(flt: dict, side: str):
        """The chosen edge, or None when it is still the library's full range.

        A one-sided cut must not store the current far edge as a future cut: the
        max-length slider at the library's longest track is not a policy.
        """
        value = flt[side]
        bound = flt["min"] if side == "lo" else flt["max"]
        if side == "lo":
            return value if value > bound else None
        return value if value < bound else None

    def whole(value):
        return None if value is None else int(round(value))

    year, duration, pop = (
        cut_context["year_filter"],
        cut_context["duration_filter"],
        cut_context["pop_filter"],
    )
    cuts = {
        "year_from": whole(cut_side(year, "lo")),
        "year_to": whole(cut_side(year, "hi")),
        "min_duration": whole(cut_side(duration, "lo")),
        "max_duration": whole(cut_side(duration, "hi")),
        "min_popularity": whole(cut_side(pop, "lo")),
        "max_popularity": whole(cut_side(pop, "hi")),
    }
    # Validate the line-up before a rename can move state files. A station that
    # resolves to nothing would go silent; the one exception is a fresh install
    # whose index is still empty, where the config itself is valid.
    candidate = config.station_from_dict(
        station_library.item_with_cuts(
            station_library.item_with_sets(base, sets), form))
    conn = store.conn()

    def _validate() -> tuple[int, bool]:
        rows = rules.rows_for_station(conn, candidate)
        return track_queries.library_size(conn), bool(rows)

    library_total, has_rows = await asyncio.to_thread(_validate)
    if library_total and not has_rows:
        return templates.TemplateResponse(
            request,
            "_saved.html",
            {
                "message": "Nothing would play: this line-up matches no playable "
                           "tracks. Nothing was saved.",
                "station_id": original_id,
            },
        )

    raw, station_id, note, error = _rename_station(_raw_stations(), station_id, new_id)
    if error:
        return templates.TemplateResponse(
            request, "_saved.html", {"message": error, "station_id": original_id}
        )
    script_changed = False
    for item in raw:
        if item.get("id") == station_id:
            script_changed = _apply_form(
                item, station_id,
                name=name, tagline=tagline, tags=tags,
                language=language, country=country, sets=sets, cuts=cuts,
                pick_mode=str(form.get("pick_mode") or "topk"),
                pick_k=str(form.get("pick_k") or ""),
                pick_temperature=str(form.get("pick_temperature") or ""),
                always_pick=str(form.get("always_pick") or ""),
                penalize_genre=str(form.get("penalize_genre") or ""),
                penalize_year=str(form.get("penalize_year") or ""),
                penalize_artist=str(form.get("penalize_artist") or ""),
                penalize_transition=str(form.get("penalize_transition") or ""),
                stream_codec=stream_codec,
            )
            break

    write_stations(raw)
    counts = await asyncio.to_thread(_rebuild_pools)
    if note or script_changed:
        # A new or changed stream is a new Liquidsoap output, and a changed name,
        # description or tag line is new Icecast metadata, so the mixer has to come
        # back with a regenerated script.
        note += " " + await asyncio.to_thread(_apply_station_script)
    message = f"Saved. Rotation: {counts.get(station_id, 0)} tracks.{note}"
    saved_item = next(item for item in raw if item.get("id") == station_id)
    library = await asyncio.to_thread(
        lambda: station_library.build(store.conn(), saved_item, form, sets=sets)
    )
    response = templates.TemplateResponse(
        request,
        "_saved.html",
        {
            "message": message,
            "station_id": station_id,
            "item": saved_item,
            "lineup": station_library.lineup_summary(sets),
            "library": library,
            "oob": True,
        },
    )
    if station_id != original_id:
        response.headers["HX-Redirect"] = f"/admin/stations/{station_id}?saved={quote(message)}"
    return response


@router.post("/admin/new-station", response_class=HTMLResponse)
async def admin_station_create(request: Request):
    """Add a station. It starts with no includes, which means the whole library."""
    form = await request.form()
    name = str(form.get("name") or "")
    new_id = str(form.get("new_id") or "")
    raw = _raw_stations()
    station_id = _slug(new_id) or _slug(name)
    if not station_id:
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
            "tagline": "",
            "tags": [],
            "language": "",
            "country": "",
            "logo": "",
            "include_artists": [],
            "exclude_artists": [],
            "include_albums": [],
            "exclude_albums": [],
            "include_tracks": [],
            "exclude_tracks": [],
            "year_from": None,
            "year_to": None,
            "min_duration": None,
            "max_duration": None,
            "min_popularity": None,
            "max_popularity": None,
            "pick_mode": "topk",
            "pick_k": config.DEFAULT_PICK_K,
            "pick_temperature": config.DEFAULT_PICK_TEMPERATURE,
            "always_pick": True,
            "penalize_genre": False,
            "penalize_year": True,
            "penalize_artist": True,
            "penalize_transition": False,
        }
    )
    write_stations(raw)

    await asyncio.to_thread(_rebuild_pools)
    await asyncio.to_thread(_apply_station_script)
    return RedirectResponse(f"/admin/stations/{station_id}?made=1", status_code=303)


@router.post("/admin/stations/{station_id}/logo")
async def admin_station_logo(request: Request, station_id: str):
    """Upload or remove a station picture.

    Stored by content hash and referenced from `stations.json`; a station id can be
    renamed without moving the file, and the old picture is pruned when nothing
    references it. The form is separate from the main station form because it is
    multipart, which the htmx save path deliberately is not.
    """
    raw = _raw_stations()
    target = next((item for item in raw if item.get("id") == station_id), None)
    if target is None:
        raise HTTPException(404, "no such station")
    form = await request.form()
    action = str(form.get("action") or "upload")

    def back(message: str, *, error: bool = False) -> RedirectResponse:
        key = "error" if error else "saved"
        return RedirectResponse(
            f"/admin/stations/{station_id}?{key}=" + quote(message), status_code=303
        )

    if action == "delete":
        target["logo"] = ""
        note = "Logo removed."
    else:
        upload = form.get("logo")
        if not isinstance(upload, UploadFile):
            return back("Choose an image first.", error=True)
        data = await upload.read(MAX_LOGO_BYTES + 1)
        if not data:
            return back("That file was empty.", error=True)
        if len(data) > MAX_LOGO_BYTES:
            return back("That image is over 2 MB.", error=True)
        ext = _image_ext(data)
        if not ext:
            return back("Use a PNG, JPEG or WebP image.", error=True)
        name = f"{hashlib.sha256(data).hexdigest()[:16]}.{ext}"
        _write_logo(config.CONFIG_DIR / "logos" / name, data)
        target["logo"] = f"logos/{name}"
        note = "Logo updated."

    write_stations(raw)
    _prune_logos(raw)
    store.reload_stations()
    return back(note)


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
    _prune_logos(raw)
    # The pool is derived, so it goes with the station; the history is not, so it
    # stays — re-creating the same id picks the ledger back up.
    for stray in (config.STATE_DIR / "pools" / f"{station_id}.m3u",
                  config.STATE_DIR / "queue" / f"{station_id}.txt"):
        stray.unlink(missing_ok=True)
    await asyncio.to_thread(_rebuild_pools)
    await asyncio.to_thread(_apply_station_script)
    return RedirectResponse(f"/admin/stations?deleted={station_id}", status_code=303)

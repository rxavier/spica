"""The console's front page, the job list and the library page."""

from __future__ import annotations

import asyncio

from .. import config
from .. import features
from .. import jobs
from .. import navidrome
from .. import pool
from .. import store
from .. import subsonic
from .. import auth
from ..queries import tracks as track_queries
from fastapi import APIRouter, Form, Request, Depends
from fastapi.responses import (
    HTMLResponse,
    RedirectResponse,
)

from .shared import (
    templates,
    _apply_station_script,
    coverage_context,
)

router = APIRouter(dependencies=[Depends(auth.require_admin_page)])


@router.get("/admin", response_class=HTMLResponse)
async def admin_home(request: Request):
    """The console has no dashboard: stations are the first thing you configure."""
    return RedirectResponse("/admin/stations", status_code=303)


@router.get("/admin/jobs", response_class=HTMLResponse)
async def admin_jobs(request: Request):
    recent = await asyncio.to_thread(jobs.recent, store.conn(), 10)
    return templates.TemplateResponse(request, "_jobs.html", {"jobs": recent})


@router.post("/admin/jobs", response_class=HTMLResponse)
async def admin_job_create(request: Request, kind: str = Form(...)):
    try:
        await asyncio.to_thread(jobs.create, store.conn(), kind)
    except ValueError as exc:
        recent = await asyncio.to_thread(jobs.recent, store.conn(), 10)
        return templates.TemplateResponse(
            request, "_jobs.html", {"jobs": recent, "error": str(exc)}
        )
    recent = await asyncio.to_thread(jobs.recent, store.conn(), 10)
    return templates.TemplateResponse(
        request, "_jobs.html", {"jobs": recent}
    )


def _library_context() -> dict:
    conn = store.conn()
    try:
        status = subsonic.scan_status()
        scan = (status.get("lastScan") or "")[:16].replace("T", " ")
        library_tracks, library_error = status.get("count"), ""
    except Exception as exc:  # Navidrome down, or the credentials are wrong
        scan, library_tracks = "", None
        library_error = f"Navidrome did not answer: {exc}"
    coverage = coverage_context(conn)
    return {
        "coverage": coverage,
        "coverage_floor": int(config.ANALYSIS_COVERAGE_FLOOR * 100),
        "analysis_enabled": config.ANALYSIS,
        "jobs": jobs.recent(conn, 10),
        "index_tracks": track_queries.library_size(conn),
        "library_tracks": library_tracks,
        "library_scan": scan,
        "library_error": library_error,
        "check_minutes": max(1, config.REFRESH_CHECK_S // 60),
    }


@router.get("/admin/library", response_class=HTMLResponse)
async def admin_library(request: Request):
    context = await asyncio.to_thread(_library_context)
    return templates.TemplateResponse(
        request,
        "admin_library.html",
        context,
    )


@router.post("/admin/rebuild", response_class=HTMLResponse)
async def admin_rebuild(request: Request):

    def _run() -> tuple[navidrome.IndexResult, dict, int]:
        conn = store.conn()
        indexed = navidrome.rebuild_index(conn, log=lambda *_: None)
        store.forget_tracks()
        safe = indexed.changed and not indexed.failed
        pruned = features.prune_library(conn, log=lambda *_: None) if safe else 0
        counts = pool.write_pools(conn, store.reload_stations()) if safe else {}
        return indexed, counts, pruned

    indexed, counts, pruned = await asyncio.to_thread(_run)
    message = f"Index: {indexed.tracks} tracks."
    if counts:
        message += " Station rotations: " + ", ".join(
            f"{k} {v}" for k, v in counts.items()) + "."
    if indexed.failed:
        message += f" {indexed.failed} album(s) failed — analysis and rotation kept."
    elif not indexed.changed:
        message += " No library changes — analysis and rotation kept."
    elif not counts:
        message += " Rotation kept."
    if pruned:
        message += f" Pruned {pruned} analysis row(s)."
    return templates.TemplateResponse(
        request,
        "_saved.html",
        {
            "message": message,
            "station_id": "",
        },
    )


@router.post("/admin/reload", response_class=HTMLResponse)
async def admin_reload(request: Request):
    message = await asyncio.to_thread(_apply_station_script)
    return templates.TemplateResponse(
        request, "_saved.html", {"message": message, "station_id": ""}
    )

"""Provider keys: Last.fm and the MusicBrainz contact."""

from __future__ import annotations

from .. import config
from .. import auth
from fastapi import APIRouter, Form, Request, Depends
from fastapi.responses import HTMLResponse

from .shared import templates

router = APIRouter(dependencies=[Depends(auth.require_admin_page)])


@router.get("/admin/settings", response_class=HTMLResponse)
async def admin_settings(request: Request):
    providers = config.provider_settings()
    return templates.TemplateResponse(
        request,
        "admin_settings.html",
        {
            "providers": providers,
            "lastfm_set": bool(providers["lastfm_key"]),
            "mb_default": config.MB_USER_AGENT,
        },
    )


@router.post("/admin/settings/providers", response_class=HTMLResponse)
async def admin_settings_providers(
    request: Request,
    lastfm_key: str = Form(""),
    mb_user_agent: str = Form(""),
    clear_lastfm: str = Form(""),
):
    current = config.provider_settings()
    new_key = "" if clear_lastfm else (lastfm_key.strip() or current["lastfm_key"])
    config.save_provider_settings(new_key, mb_user_agent.strip())
    response = templates.TemplateResponse(
        request,
        "_saved.html",
        {"message": "Providers saved. The next job uses them — no restart.", "station_id": ""},
    )
    response.headers["HX-Refresh"] = "true"
    return response

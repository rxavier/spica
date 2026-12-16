"""HTTP surface + the loop that feeds the stations.

One process: uvicorn serves /status while a background task asks the picker for the
next track. By default it does that whether or not anybody is listening; a station with
``always_pick`` off waits for a live mount and a listener.
"""

from __future__ import annotations

import asyncio
import logging
import os
import time
from contextlib import asynccontextmanager

from fastapi import FastAPI, HTTPException, Request

from . import air
from . import bootstrap
from . import config, features, icecast, mixer, navidrome, picker, plays, pool, presence, queue, store, subsonic, web
from . import synthetic
from . import enrich as enrich_mod
from . import genres as genre_lib
from . import jobs
from . import liqgen
from . import ranker as ranker_module
from . import tagger as tagger_module
from .queries import tracks as track_queries

logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
# The Icecast status page is polled every 2 s; httpx logs each request at INFO.
logging.getLogger("httpx").setLevel(logging.WARNING)
logging.getLogger("httpcore").setLevel(logging.WARNING)
log = logging.getLogger("radio")

LAST = air.LAST
QUIET_SINCE: dict[str, float] = {}
INDEX_STAMP: list[float] = [0.0]


async def loop() -> None:
    while True:
        try:
            stamp = store.db_path().stat().st_mtime if store.db_path().exists() else 0.0
            if stamp and stamp != INDEX_STAMP[0]:
                if INDEX_STAMP[0]:
                    store.forget_tracks()  # the worker rebuilt the index underneath it
                    log.info("index changed on disk — reloaded the track lookup")
                INDEX_STAMP[0] = stamp
            states = icecast.listen_states()
            snapshot_current = icecast.snapshot_is_current()
            for st in store.stations():
                # The mixer stamps every track it starts, which is the only witness
                # that keeps working when the mount is closed and the station plays on.
                fresh = await asyncio.to_thread(mixer.now_lines, st)
                if st.now_file.exists():
                    if not queue.recent(st, 1):
                        # A fresh station has one track on air and no ledger yet.
                        # Seed it so the picker has a real context and the page is
                        # not showing "no plays" under a playing song.
                        current = await asyncio.to_thread(mixer.now_tail, st)
                        if current:
                            plays.record(st, current)
                            fresh = [line for line in fresh if line != current]
                    for line in fresh:
                        plays.record(st, line)
                else:
                    plays.observe(st, states.get(st.mount).title if states.get(st.mount) else "")
                stopped = await _close_if_silent(st, states)
                if not synthetic.is_synthetic(st):
                    remaining = [m for m in st.mounts if m not in stopped and m in states]
                    off_air = bool(stopped) and not remaining
                    if (not off_air and snapshot_current
                            and icecast.live_mount(states, st) is None
                            and not synthetic.recently_live(st)):
                        off_air = True
                    if off_air:
                        await asyncio.to_thread(synthetic.enter, st)
                if synthetic.is_synthetic(st):
                    LAST[st.id] = {
                        **LAST.get(st.id, {}),
                        "listeners": 0,
                        "why": "off air — synthetic clock",
                    }
                    continue
                if queue.queued(st):
                    continue
                # A station can ask to be programmed only while somebody can hear it.
                # The default programs continuously: the synthetic clock advances
                # off-air tracks without decoding, and the encoders stay demand-gated.
                n = icecast.total_listeners(states, st)
                if not st.always_pick:
                    if icecast.live_mount(states, st) is None:
                        LAST[st.id] = {**LAST.get(st.id, {}), "why": "off air — no mount"}
                        continue
                    presence_now = presence.report(st.id, n)
                    if not presence_now["listening"]:
                        LAST[st.id] = {**LAST.get(st.id, {}), "listeners": n,
                                       "why": presence_now["reason"]}
                        continue
                # One queue read gives both the wait count and the picker's
                # exclusions; asking twice was a second telnet round-trip per pick.
                waiting = await asyncio.to_thread(mixer.pending_uris, st)
                queued: list[str] = []
                if waiting is None:
                    # No control connection: fall back to a cooldown so a broken
                    # telnet can never stack picks again. Picking still works — the
                    # queue is a file — we just cannot see what is already waiting.
                    if time.time() - LAST.get(st.id, {}).get("pushed", 0.0) < config.PICK_COOLDOWN:
                        continue
                else:
                    if len(waiting) >= config.KEEP_AHEAD:
                        # One waiting means one waiting: `>=` keeps the loop from
                        # stocking a second pick while the first is still queued.
                        continue
                    queued = [track_id for uri in waiting
                              if (track_id := subsonic.song_id(uri))]
                p = await asyncio.to_thread(
                    picker.pick_next, store.library(), st, queued=queued
                )
                if p is None:
                    LAST[st.id] = {**LAST.get(st.id, {}), "listeners": n, "why": "pick failed — playlist continues"}
                    continue
                aired = await asyncio.to_thread(air.air_pick, st, p, log=log.info)
                if not aired.ok:
                    # Someone else filled the slot while the picker was thinking.
                    # Their track airs; this pick is dropped rather than replacing
                    # it, and is not logged as played.
                    LAST[st.id] = {**LAST.get(st.id, {}), "listeners": n, "why": aired.why}
                    log.info("[%s] dropped a pick: %s is already waiting", st.id, queue.queued(st))
                    continue
                log.info("[%s] queued %s — %s (%s)", st.id, p.track.title, p.track.artist, p.reason[:60])
        except Exception as exc:  # keep the loop alive whatever happens
            log.warning("loop error: %s", exc)
        await asyncio.sleep(config.POLL_S)


async def _close_if_silent(st: config.Station, states: dict) -> set[str]:
    """Stop encoding any stream of this station that nobody is listening to.

    Per stream, not per station: an Opus listener should not keep the FLAC encoder
    running. Returns the mounts this tick stopped; the caller hands the clock to the
    synthetic scheduler when nothing live remains.
    """
    stopped: set[str] = set()
    for codec in st.stream_set:
        mount = st.mount_for(codec)
        key = f"{st.id}/{codec}"
        state = states.get(mount)
        if state is None or state.listeners > 0:
            QUIET_SINCE.pop(key, None)
            continue
        since = QUIET_SINCE.setdefault(key, time.time())
        if time.time() - since >= config.IDLE_STOP_S:
            if await asyncio.to_thread(mixer.stop, st, codec):
                log.info("[%s] closed %s after %ds without listeners",
                         st.id, codec, config.IDLE_STOP_S)
                stopped.add(mount)
            QUIET_SINCE.pop(key, None)
    return stopped


async def _synthetic_loop() -> None:
    """Advance off-air stations on their own wall clock, off the event loop."""
    while True:
        try:
            await asyncio.to_thread(synthetic.tick_all)
        except Exception as exc:  # noqa: BLE001 - a clock error must not kill serving
            log.warning("synthetic clock error: %s", exc)
        await asyncio.sleep(1.0)


def sync_models() -> None:
    """Fetch the pinned model revisions before serving. Offline is not fatal."""
    for module, directory in ((ranker_module, config.RANKER_DIR),
                              (tagger_module, config.TAGGER_DIR)):
        try:
            module.fetch(directory, log=log.info)
        except Exception as exc:  # noqa: BLE001 - keep serving the cached model
            log.warning("model sync failed for %s: %s", directory.name, exc)


def _warn_stale_script() -> None:
    """An existing install keeps its old generated script until it is regenerated."""
    path = os.environ.get("SPICA_LIQ") or str(config.CONFIG_DIR / "spica.liq")
    try:
        with open(path, encoding="utf-8") as fh:
            text = fh.read()
    except OSError:
        return
    if 'output.dummy(id="clock_' in text:
        log.warning(
            "spica.liq still contains its old clock_ output.dummy; regenerate it "
            "(save a station or POST /liq) and restart the mixer — the old script "
            "will run a second clock beside the synthetic one"
        )


@asynccontextmanager
async def lifespan(app: FastAPI):
    bootstrap.ensure()
    _warn_stale_script()
    sync_models()
    # Build the one shared Library now so the loop and the web handlers agree on
    # its caches and this pick's draw seed.
    store.library()
    # One thread reads Icecast's status page for everybody; see icecast.py.
    icecast.start_refresher()
    states = icecast.refresh()
    confirmed = icecast.snapshot_is_current()
    # Outputs start closed, so this cannot disturb anyone: the pool simply
    # begins where the station left off instead of rewinding to line one.
    pool.resume_after_now_playing(store.conn(), store.stations(), log=log.info)
    await asyncio.to_thread(synthetic.startup, store.stations(), states, confirmed)
    task = asyncio.create_task(loop())
    clock = asyncio.create_task(_synthetic_loop())
    yield
    task.cancel()
    clock.cancel()


app = FastAPI(title="radio", lifespan=lifespan)
app.include_router(web.router)
app.mount("/static", web.static, name="static")


@app.middleware("http")
async def no_stale_assets(request, call_next):
    """A deploy must show up on the next refresh, not the next cache expiry.

    The page, its CSS and its JS change together, and a browser holding yesterday's
    player.js next to today's markup is a broken button — so all three revalidate.
    """
    response = await call_next(request)
    ctype = response.headers.get("content-type", "")
    path = request.url.path
    if ctype.startswith("text/html") or (path.startswith("/static/") and path.endswith((".js", ".css"))):
        response.headers["cache-control"] = "no-store"
    return response


@app.get("/health")
async def health() -> dict:
    return {
        "ok": True,
        "analysis": config.ANALYSIS,
        "stations": [st.id for st in store.stations()],
    }


@app.get("/status")
async def status(request: Request) -> dict:
    """What every station is doing, for anything that is not the web page.

    Carries the track split into artist and title, plus an absolute URL to its
    cover, so a dashboard or a Home Assistant sensor does not have to scrape the
    page or know about album ids.
    """
    states = icecast.listen_states()
    # Behind Caddy the request arrives over http, so base_url would hand out http://
    # links on an https page. The public address, when configured, is the truth.
    base = web.public_base(request)
    out = {}
    for st in store.stations():
        live = icecast.live_mount(states, st)
        mount = live[1] if live else None
        now = await asyncio.to_thread(web.now_playing, st, states)
        timing = await asyncio.to_thread(web.now_timing, st, now)
        history = await asyncio.to_thread(
            web.history_items, st, 10,
            current_track_id=now.get("track_id", ""),
            current_started=timing["started_epoch"],
        )
        # now_playing already asked the mixer once; do not pay for a second telnet
        # read just to name the next track.
        queued = now.get("queued_track")
        current = web.api_song(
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
        streams = [
            {
                **row,
                "url": web.station_stream_url(base, st, row["codec"]),
            }
            for row in web.stream_states(st, states)
        ]
        out[st.id] = {
            "name": st.name,
            "description": st.tagline,
            "genres": list(st.advertised_genres),
            "language": st.language,
            "country": st.country,
            "mount": st.mount,
            "streams": streams,
            "listeners": mount.listeners if mount else 0,
            "on_air": mount.title if mount else "",
            # The same fields the page shows, for clients that are not the page.
            "artist": current["artist"],
            "title": current["title"],
            "album": current["album"],
            "source": now.get("source_label", ""),
            "art": current["art"],
            # One stable address per station, with the uploaded logo when it has one.
            "logo": web.station_logo_url(base, st),
            "queued": now.get("queued", queue.queued(st)),
            "next": web.api_song(queued, base) if queued else None,
            "elapsed": timing["elapsed"],
            "duration": timing["duration"],
            "started_at": timing["started_at"],
            "history": [
                {
                    **web.api_song(row, base),
                    "played_at": row.get("played_at_iso", ""),
                    "source": row.get("source_label", ""),
                }
                for row in history
            ],
            "pool": web.pool_size(st),
            "last": LAST.get(st.id, {}),
            "presence": {
                **presence.relay_summary(st.id),
                "heartbeat_age": round(presence.heartbeat_age(st.id), 1),
                "listening": presence.listening(st.id, mount.listeners if mount else 0),
            },
        }
    return {"stations": out, "icecast": config.ICECAST_URL}


@app.post("/pick/{station_id}")
async def force_pick(station_id: str) -> dict:
    st = web.station_or_404(station_id)
    p = await asyncio.to_thread(picker.pick_next, store.library(), st)
    if p is None:
        raise HTTPException(422, "pick failed (nothing playable)")
    aired = await asyncio.to_thread(air.air_pick, st, p, displace=True, log=log.info)
    if not aired.ok:
        raise HTTPException(409, aired.why)
    return {"station": st.id, "track": p.track.as_line(), "why": p.reason}


@app.post("/rebuild")
async def rebuild() -> dict:
    """Re-index Navidrome and rewrite every pool.

    The connection and the station rack come from `store`, the same ones the rest
    of the process uses.
    """

    def _run() -> dict:
        conn = store.conn()
        indexed = navidrome.rebuild_index(conn, log=log.info)
        safe = indexed.changed and not indexed.failed
        pruned = features.prune_library(conn, log=log.info) if safe else 0
        counts = pool.write_pools(conn, store.stations(), log=log.info) if safe else {}
        return {"tracks": indexed.tracks, "pools": counts, "pruned": pruned,
                "changed": indexed.changed, "failed": indexed.failed}

    return await asyncio.to_thread(_run)


@app.post("/liq")
async def render_liq() -> dict:
    """Regenerate the Liquidsoap config from stations.json (then restart `mixer`)."""
    def _run() -> str:
        password = os.environ.get("ICECAST_SOURCE_PASSWORD", "")
        if not password:
            raise HTTPException(500, "ICECAST_SOURCE_PASSWORD not set in the picker env")
        return str(liqgen.write(store.stations(), password))

    path = await asyncio.to_thread(_run)
    return {"ok": True, "path": path, "stations": [s.id for s in store.stations()]}


@app.post("/enrich")
async def enrich_ids(limit: int = 0) -> dict:
    """Fill artist MBIDs from Navidrome's own artist records, then MusicBrainz."""
    def _run() -> dict:
        conn = store.library().conn
        outstanding = track_queries.artists_missing_mbid(conn)
        if limit:
            outstanding = outstanding[:limit]
        # Navidrome knows the artist it indexed, so ask it before asking anyone
        # else: one call per artist, and no search that can land on a namesake.
        resolved = 0
        for row in outstanding:
            mbid = enrich_mod.navidrome_artist_mbid(row["artist_id"])
            if mbid:
                enrich_mod.remember_mbid(conn, row["artist"], mbid, "navidrome")
                resolved += 1
        todo = track_queries.artists_missing_mbid_with_album(conn)
        if limit:
            todo = todo[:limit]
        ok = 0
        for row in todo:
            mbid, _ = enrich_mod.mb_release_artist(row["album"])
            if mbid:
                enrich_mod.remember_mbid(conn, row["artist"], mbid, "musicbrainz-release")
                ok += 1
        return {"from_navidrome": resolved, "musicbrainz_resolved": ok, "requested": len(todo)}

    return await asyncio.to_thread(_run)


@app.get("/genres")
async def genres() -> dict:
    """Canonical vocabulary, the raw labels behind it, and what's still unmapped."""
    return await asyncio.to_thread(navidrome.genre_report, store.library().conn)


@app.get("/aliases")
async def aliases() -> dict:
    """The operator merge rules currently in force (empty until you add some)."""
    return {
        "file": str(genre_lib.alias_path()),
        "operator": await asyncio.to_thread(lambda: genre_lib.operator_aliases()),
        "builtin": genre_lib.BUILTIN,
    }


@app.get("/coverage")
async def coverage() -> dict:
    """What the picker knows: genre coverage, plus analysis and loudness when on."""
    return await asyncio.to_thread(web.coverage_context, store.library().conn)


@app.post("/jobs")
async def create_job(body: dict) -> dict:
    """Queue background work: {"kind": "refresh"}."""
    kind = str(body.get("kind") or "")
    try:
        job_id = await asyncio.to_thread(jobs.create, store.library().conn, kind)
    except ValueError as exc:
        raise HTTPException(400, str(exc)) from exc
    return {"ok": True, "id": job_id, "job": await asyncio.to_thread(jobs.get, store.library().conn, job_id)}


@app.get("/jobs")
async def list_jobs(limit: int = 10) -> dict:
    return {"jobs": await asyncio.to_thread(jobs.recent, store.library().conn, limit)}


def main() -> None:
    import uvicorn

    # Bind all interfaces inside the container: the published port is already
    # restricted to 127.0.0.1 on the host, and a container bound to its own
    # loopback is unreachable through docker's port mapping.
    uvicorn.run(
        app,
        host="0.0.0.0",
        port=8030,
        log_level="info",
    )


if __name__ == "__main__":
    main()

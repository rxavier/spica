"""The worker: runs one queued job at a time, in its own container.

Nothing heavy happens in the picker — it only writes a row into `jobs`. This
process polls that table, claims a job, and reports progress back, so the API
stays responsive and the worker can be capped or stopped on its own.

The job kinds live in `spica.worker_jobs`, one module each. This file is the loop:
claim, run, report, and notice a changed library when idle.
"""

from __future__ import annotations

import sqlite3
import sys
import time
from pathlib import Path

from . import bootstrap
from . import config, features, jobs, navidrome, subsonic
from . import ranker as ranker_module
from . import tagger as tagger_module
from . import tags as tag_store
from . import years as year_lib
from .queries import jobs as job_queries
from .queries import index as index_queries
from .queries import tags as tag_queries
from .queries import tracks as track_queries
from .worker_jobs import (
    missing_musicbrainz,
    missing_popularity,
    missing_years,
    run_analysis,
    run_musicbrainz,
    run_popularity,
    run_refresh,
    run_reembed,
    run_retag,
    run_years,
)

POLL_SECONDS = 5
# How often an idle worker re-checks the installed models, and retries a failed
# re-embed/re-tag. Cheap when the pins have not moved (one hash + two counts).
MODEL_CHECK_S = 60
# How long a failed job waits before the same kind is tried again.
RETRY_S = 3600
# The platform warning should appear once, not on every idle tick.
_ANALYSIS_UNAVAILABLE = False


def _due(conn, kind: str, enabled: bool, backlog) -> bool:
    """A backfill has work, the feature is on, and a recent failure is not blocking.

    The shape is the same for every sliced kind: a shrinking backlog is progress, so
    unlike FOLLOWUPS this ignores growth; a failure waits an hour. ``backlog`` is a
    zero-argument callable so the kind-specific store can be opened and closed here.
    """
    if not enabled:
        return False
    if job_queries.pending(conn, kind):
        return False
    last = jobs.last(conn, kind)
    if last is not None and last["status"] == "failed":
        if time.time() - float(last["finished_at"] or 0) < RETRY_S:
            return False
    try:
        return backlog() > 0
    except Exception as exc:
        print(f"{kind}: could not count the backlog: {exc}", flush=True)
        return False


def _analysis_due(conn) -> bool:
    """The feature backfill has work, an extractor exists for this host, and
    nothing is pending for it."""
    global _ANALYSIS_UNAVAILABLE

    if config.EXTRACTOR_BINARY and not Path(config.EXTRACTOR_BINARY).is_file():
        if not _ANALYSIS_UNAVAILABLE:
            print(f"analysis: SPICA_EXTRACTOR points to {config.EXTRACTOR_BINARY}, "
                  "which does not exist", flush=True)
            _ANALYSIS_UNAVAILABLE = True
        return False

    from spica_analyzer import extractor as extractor_module

    if not extractor_module.available(override=config.EXTRACTOR_BINARY,
                                      bundled=config.BUNDLED_EXTRACTOR):
        if not _ANALYSIS_UNAVAILABLE:
            print("analysis: no extractor for this platform — the backfill is off",
                  flush=True)
            _ANALYSIS_UNAVAILABLE = True
        return False
    _ANALYSIS_UNAVAILABLE = False

    def backlog() -> int:
        store = features.connect(readonly=True)
        if store is None:
            # No store yet: a library with playable tracks is the backlog.
            return track_queries.library_size(conn)
        try:
            pending = year_lib.pending_track_ids(conn)
            version = tag_store.current_version_or_none()
            tags_pending = tag_queries.pending(store, version) if version else 0
            return (len(features.todo(conn, store, skip=pending))
                    + tags_pending)
        finally:
            store.close()

    return _due(conn, "analysis", config.ANALYSIS, backlog)


def stale_reason(conn) -> str:
    """Why the index should be rebuilt, or "" when it is current.

    The scan mark is the primary check: any completed Navidrome scan changes it, so
    a replacement or a metadata edit is noticed even when the track count does not
    move. A partial paging advances the mark and sets a retry window, so one
    unreadable album does not rebuild the library on every check.
    """
    # Raises when Navidrome is unreachable; the loop logs it and retries on the next
    # tick. That is distinct from the index being current.
    status = subsonic.scan_status()
    if status.get("scanning"):
        return ""  # never index a library that is mid-scan
    last_scan = str(status.get("lastScan") or "")
    indexed_scan = index_queries.meta(conn, "last_scan")
    if last_scan and last_scan != indexed_scan:
        return f"Navidrome scanned at {last_scan}"
    if index_queries.meta(conn, "scan_failed"):
        retry_after = int(index_queries.meta(conn, "scan_retry_after") or 0)
        if retry_after > time.time():
            return ""
        return "retrying the albums that failed"
    have = track_queries.library_size(conn)
    theirs = int(status.get("count") or 0)
    if theirs and theirs != have:
        return f"library has {theirs} tracks, index has {have}"
    return ""


HANDLERS = {"refresh": run_refresh, "popularity": run_popularity,
            "musicbrainz": run_musicbrainz, "years": run_years,
            "analysis": run_analysis, "reembed": run_reembed,
            "retag": run_retag}
# Refuse to start when a queued kind has no handler, rather than failing with a
# KeyError after the job has waited its turn.
if set(HANDLERS) != set(jobs.KINDS):
    raise RuntimeError(
        f"job handlers and kinds disagree: {sorted(set(HANDLERS) ^ set(jobs.KINDS))}"
    )

# The follow-ups worth queueing when the index changes: years feed the ranker,
# genres decide what a station may play, and popularity is the extra. The audio
# backfill is checked in the same pass (see queue_followups), not after them.
FOLLOWUPS = (
    ("years", missing_years, "release year check(s) waiting"),
    ("musicbrainz", missing_musicbrainz, "artist(s) and release(s) without genres"),
    ("popularity", missing_popularity, "track(s) without a listen count"),
)
if not {kind for kind, _counter, _label in FOLLOWUPS} <= set(jobs.KINDS):
    raise RuntimeError(
        f"follow-up kinds are not job kinds: "
        f"{sorted({kind for kind, _c, _l in FOLLOWUPS} - set(jobs.KINDS))}"
    )


def _retry_due(conn: sqlite3.Connection, kind: str, after: float = RETRY_S) -> bool:
    """True when the last attempt at this job failed long enough ago to try again."""
    last = jobs.last(conn, kind)
    if last is None or last["status"] != "failed":
        return False
    return time.time() - float(last["finished_at"] or 0) > after


def queue_model_work(conn: sqlite3.Connection) -> None:
    """Queue the work a changed model implies: re-embed and re-tag.

    The installed revision is the source of truth. Embeddings and tags are keyed
    by the model id, so a mismatch means the caches describe a model that is no
    longer installed. Nothing needs to be remembered at deploy time.
    """
    if not config.ANALYSIS:
        return
    try:
        ranker_module.fetch(config.RANKER_DIR)
        tagger_module.fetch(config.TAGGER_DIR)
    except Exception as exc:  # noqa: BLE001 - offline is not fatal here
        print(f"model sync failed: {exc}", flush=True)
        return
    store = features.connect(readonly=True)
    if store is None:
        return
    try:
        model = ranker_module.model_id(config.RANKER_DIR)
        # Feature rows without an embedding: the model changed, or the year did.
        # Tracks that have no features at all are the analysis backlog's job, not
        # a model mismatch — counting them queued a do-nothing re-embed forever.
        remaining = features.count_embedding_todo(store, model)
        if remaining:
            print(f"{remaining} track(s) to embed for {model} — queueing", flush=True)
            jobs.create(conn, "reembed")
        version = tag_store.current_version_or_none()
        pending = tag_queries.pending(store, version) if version else 0
        if pending:
            print(f"{pending} track(s) to tag for {version} — queueing", flush=True)
            jobs.create(conn, "retag")
    except Exception as exc:  # noqa: BLE001 - a cache check must not stop the worker
        print(f"model caches: {exc}", flush=True)
    finally:
        store.close()


def queue_followups(conn: sqlite3.Connection, seen: dict[str, int]) -> bool:
    """Queue the cheap jobs the index's gaps call for. True if one was queued.

    `seen` is the backlog this process last looked at. A track with no figure on any
    provider never gets one, so the rule is "the backlog grew since last time", not
    "there is a backlog" — otherwise the same unfillable gaps are retried forever.

    One network job per pass, but the analysis backlog is checked in the same pass.
    That queues its first slice behind the network job instead of after years, genres
    and popularity have all finished; the requeued slices then alternate with the
    remaining network jobs.
    """
    queued = False
    for kind, counter, label in FOLLOWUPS:
        try:
            missing = counter(conn)
        except Exception as exc:
            print(f"{kind}: could not count the backlog: {exc}", flush=True)
            continue
        due = (missing and missing > seen.get(kind, -1)) or _retry_due(conn, kind)
        seen[kind] = missing
        if due:
            print(f"{missing} {label} — queueing", flush=True)
            jobs.create(conn, kind)
            queued = True
            break
    if _analysis_due(conn):
        print("audio analysis backlog — queueing", flush=True)
        jobs.create(conn, "analysis")
        queued = True
    return queued


def main() -> int:
    bootstrap.ensure(verbose=False)
    config.ensure_dirs()
    conn = navidrome.connect(config.STATE_DIR / "index.db")
    jobs.ensure_schema(conn)
    # A job marked running belongs to a process that no longer exists: this one has
    # just started. Leaving it there blocks every future job of that kind, and these
    # jobs are resumable by construction — each one recomputes what is still missing
    # when it starts — so it goes back in the queue rather than being called failed.
    with conn:
        stale = job_queries.requeue_running(conn)
    if stale:
        print(f"{stale} interrupted job(s) queued again", flush=True)
    queue_model_work(conn)
    print(f"worker ready — polling for jobs every {POLL_SECONDS}s", flush=True)
    last_stale = 0.0
    last_idle = 0.0
    last_models = 0.0
    # The backlog this process last saw, per job kind. Seeded from the current
    # index so a restart does not re-ask for gaps no provider can fill; a real
    # change still shows up as growth on the next tick.
    seen: dict[str, int] = {}
    for kind, counter, _ in FOLLOWUPS:
        try:
            seen[kind] = counter(conn)
        except Exception:
            seen[kind] = 0
    while True:
        # Staleness has its own clock and runs even when slices are queued: a scan
        # must not wait behind a whole backfill. The queue is FIFO, so the refresh
        # waits at most for the job that is already running.
        if time.time() - last_stale > config.REFRESH_CHECK_S:
            last_stale = time.time()
            try:
                why = stale_reason(conn)
            except Exception as exc:
                print(f"staleness check failed: {exc}", flush=True)
                why = ""
            if why:
                print(f"index stale ({why}) — queueing refresh", flush=True)
                jobs.create(conn, "refresh")
        try:
            job = jobs.claim(conn)
        except sqlite3.Error as exc:
            # A locked database must not take the worker down with it: the job it
            # was about to claim is still queued, and the next pass will get it.
            print(f"could not claim a job: {exc}", flush=True)
            time.sleep(POLL_SECONDS)
            continue
        if not job:
            # Nothing queued. Re-check the installed models often: a swap must not
            # wait for a restart, and a failed re-embed/re-tag must be retried.
            if time.time() - last_models > MODEL_CHECK_S:
                last_models = time.time()
                queue_model_work(conn)
            # Every REFRESH_CHECK_S, see whether the gaps the follow-ups fill have
            # moved. This keeps the whole-library counts off the idle path; the scan
            # check above already covers the library itself.
            if time.time() - last_idle > config.REFRESH_CHECK_S:
                last_idle = time.time()
                if queue_followups(conn, seen):
                    continue
            time.sleep(POLL_SECONDS)
            continue
        kind, job_id = job["kind"], job["id"]
        print(f"job {job_id} {kind}: start", flush=True)
        result = None
        try:
            result = HANDLERS[kind](conn, job_id)
            jobs.finish(conn, job_id, result)
            print(f"job {job_id} {kind}: done {result}", flush=True)
        except Exception as exc:  # a bad job must not kill the worker
            jobs.fail(conn, job_id, str(exc))
            print(f"job {job_id} {kind}: FAILED {exc}", flush=True)
        if (kind in jobs.SLICED and result
                and (result or {}).get("remaining")):
            # Give another due kind the slot before this slice's successor, so a
            # backfill does not hold the queue for hours.
            try:
                queue_followups(conn, seen)
                jobs.create(conn, kind)
            except sqlite3.Error as exc:
                print(f"could not queue the next {kind} slice: {exc}", flush=True)
        # The backlog just moved; let the next idle tick judge it.
        last_idle = 0.0


if __name__ == "__main__":
    sys.exit(main() or 0)

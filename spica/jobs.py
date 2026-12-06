"""Background jobs: queue, progress, and the "how much does the picker know" numbers.

Deliberately small. The picker stays responsive because it only ever *writes a
row*; the heavy work runs in the `spica-worker` container, which polls this table.
No broker, no socket, no docker API — one SQLite table in `index.db`, which both
processes already share.

A job is resumable by construction: each kind recomputes what is still missing
when it starts, so a crash or a restart continues instead of redoing the work.
"""

from __future__ import annotations

import json
import math
import sqlite3
import time
from datetime import datetime

from . import config, ledger
from . import years as year_store
from .queries import jobs as job_queries

# The one list of job kinds: database/log/URL name -> what the operator calls it.
# `worker.HANDLERS` is validated against this at import, and the admin page's
# buttons are checked against it by the tests, so a new kind cannot half-exist.
KIND_LABELS: dict[str, str] = {
    "refresh": "Library refresh",
    "popularity": "Popularity",
    "musicbrainz": "MusicBrainz genres",
    "years": "MusicBrainz years",
    "analysis": "Audio analysis",
    "reembed": "Re-embed changed years",
}
KINDS = tuple(KIND_LABELS)

# Kinds that can run out of a slice with work left: the worker requeues them for
# the rest rather than treating the slice as the whole backlog.
SLICED = frozenset({"analysis", "years", "musicbrainz"})
if not SLICED <= set(KINDS):
    raise RuntimeError(f"sliced kinds are not job kinds: {sorted(SLICED - set(KINDS))}")


def ensure_schema(conn: sqlite3.Connection) -> None:
    job_queries.ensure_schema(conn)


def create(conn: sqlite3.Connection, kind: str) -> int:
    """Queue a job. Re-queues instead of stacking duplicates of the same kind."""
    if kind not in KINDS:
        raise ValueError(f"unknown job kind {kind!r}; expected one of {KINDS}")
    row = job_queries.pending(conn, kind)
    if row:
        return row["id"]
    with conn:
        return job_queries.insert(conn, kind, int(time.time()))


def claim(conn: sqlite3.Connection) -> sqlite3.Row | None:
    """Atomically take the oldest queued job, so two workers never share one."""
    with conn:
        return job_queries.claim(conn, int(time.time()))


def progress(conn: sqlite3.Connection, job_id: int, done: int, total: int) -> None:
    with conn:
        job_queries.progress(conn, job_id, done, total)


def finish(conn: sqlite3.Connection, job_id: int, result: dict | None = None) -> None:
    with conn:
        job_queries.finish(conn, job_id, int(time.time()), json.dumps(result or {}))


def fail(conn: sqlite3.Connection, job_id: int, message: str) -> None:
    with conn:
        job_queries.fail(conn, job_id, int(time.time()), str(message)[:500])


def last(conn: sqlite3.Connection, kind: str) -> sqlite3.Row | None:
    """The most recent job of this kind, whatever became of it."""
    return job_queries.last(conn, kind)


def get(conn: sqlite3.Connection, job_id: int) -> dict | None:
    row = job_queries.get(conn, job_id)
    return dict(row) if row else None


def _iso(ts) -> str:
    """An ISO stamp the page can localise, or ""."""
    return ledger.utc_stamp(int(ts)) if ts else ""


def _local(ts) -> str:
    """The server's own clock, for a browser that cannot localise the stamp."""
    if not ts:
        return ""
    return datetime.fromtimestamp(int(ts), tz=config.LOCAL_TZ).strftime("%Y-%m-%d %H:%M")


def _took(row: dict) -> str:
    """How long the job ran, in the plainest form."""
    start, end = row.get("started_at"), row.get("finished_at")
    if not start:
        return ""
    seconds = max(0, int((end or time.time()) - start))
    if seconds < 60:
        return f"{seconds}s"
    minutes, rest = divmod(seconds, 60)
    if minutes < 60:
        return f"{minutes}m {rest:02d}s" if rest else f"{minutes}m"
    hours, rest = divmod(minutes, 60)
    return f"{hours}h {rest:02d}m"


_WORDS = {"found": "with genres", "artists": "artists", "tracks": "tracks",
          "albums": "albums", "releases": "releases",
          "release_found": "releases found"}
_ZERO_SILENT = {"pruned", "failed", "artists", "found", "releases",
                "release_found", "tracks_from_release", "inferred"}


def _note(row: dict) -> str:
    """The result line, as a sentence rather than as JSON."""
    raw = (row.get("result") or "").strip()
    if raw:
        try:
            data = json.loads(raw)
        except json.JSONDecodeError:
            data = None
        if isinstance(data, dict) and data:
            parts = []
            for key, value in data.items():
                if key == "pools":
                    if isinstance(value, dict) and value:
                        parts.append(", ".join(f"{k} {v:,}" for k, v in value.items())
                                     + " in pools")
                elif isinstance(value, bool):
                    if value:
                        parts.append(_WORDS.get(key, key.replace("_", " ")))
                elif isinstance(value, int):
                    # Zero in these fields is the quiet/usual case; do not spell it out.
                    if value or key not in _ZERO_SILENT:
                        parts.append(f"{value:,} {_WORDS.get(key, key.replace('_', ' '))}")
                else:
                    parts.append(f"{key.replace('_', ' ')} {value}")
            return " · ".join(parts)
        if isinstance(raw, str) and not raw.startswith("{"):
            return raw
    message = (row.get("message") or "").strip()
    if message:
        return message
    if row.get("total"):
        return f"{row['done']:,} of {row['total']:,}"
    return ""


def recent(conn: sqlite3.Connection, limit: int = 10) -> list[dict]:
    rows = job_queries.recent(conn, limit)
    out = []
    for row in rows:
        item = dict(row)
        item["started_iso"] = _iso(item.get("started_at"))
        finished = item.get("finished_at") or item.get("created_at")
        item["finished_iso"] = _iso(finished)
        item["finished_local"] = _local(finished)
        item["took"] = _took(item)
        item["note"] = _note(item)
        item["label"] = KIND_LABELS.get(item.get("kind", ""), item.get("kind", ""))
        out.append(item)
    return out


_coverage_cache: tuple[object, float, dict] | None = None
_COVERAGE_TTL_S = 5.0


def coverage(conn: sqlite3.Connection) -> dict:
    """What the picker actually knows — the numbers the library page acts on.

    Five full-table counts, and the page polls them. Kept for a few seconds per
    connection; a caller that adds to the returned dict gets its own copy.
    """
    global _coverage_cache
    now = time.monotonic()
    if (_coverage_cache is not None and _coverage_cache[0] is conn
            and now - _coverage_cache[1] < _COVERAGE_TTL_S):
        return dict(_coverage_cache[2])
    counts = job_queries.coverage_counts(conn)
    total = counts["total"]
    genre_known = counts["genre_known"]
    popularity_known = counts["popularity_known"]

    def pack(known: int, of: int = 0) -> dict:
        of = of or total
        return {
            "known": known,
            "total": of,
            "remaining": max(0, of - known),
            "percent": math.floor(known * 1000.0 / of) / 10 if of else 0.0,
        }

    out = {
        "genres": pack(genre_known),
        "years": year_store.status(conn),
        "popularity": pack(popularity_known),
    }
    _coverage_cache = (conn, now, out)
    return dict(out)

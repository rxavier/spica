"""ListenBrainz listen counts; a track without an MBID stays unknown."""

from __future__ import annotations

import time

from .. import enrich, jobs
from ..queries import enrichment as enrich_queries
from ..queries import tracks as track_queries


def run_popularity(conn, job_id: int, log=print) -> dict:
    """Fill the popularity store from ListenBrainz, in batches.

    A track without a recording MBID cannot be looked up at all; it stays unknown
    and the station's relative-popularity knob simply ignores it.
    """
    todo = track_queries.tracks_missing_popularity(conn)
    total = len(todo)
    jobs.progress(conn, job_id, 0, total)
    if not total:
        return {"tracks": 0, "note": "every track with an id has a popularity figure"}

    stored = 0
    for i in range(0, len(todo), 100):
        batch = todo[i : i + 100]
        found = enrich.lb_popularity([r["mbz_recording"] for r in batch])
        rows = [
            (r["id"], found[r["mbz_recording"]]["playcount"],
             found[r["mbz_recording"]]["users"], "listenbrainz", int(time.time()))
            for r in batch
            if r["mbz_recording"] in found
        ]
        if rows:
            with conn:
                enrich_queries.replace_popularity(conn, rows)
            stored += len(rows)
        jobs.progress(conn, job_id, min(i + 100, total), total)
        log(f"popularity: {min(i + 100, total)}/{total} ({stored} stored)")
    return {"tracks": total, "stored": stored}


def missing_popularity(conn) -> int:
    """Tracks the stations could lean on but have no figure for yet."""
    return enrich_queries.missing_popularity(conn)



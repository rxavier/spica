"""First-release years: one lookup per release, hits and misses cached."""

from __future__ import annotations

import time

from .. import config, enrich, jobs
from .. import years as year_lib
from ..queries import enrichment as enrich_queries
from ..queries import tracks as track_queries


def missing_years(conn) -> int:
    """Release/recording lookups the years job has not made yet."""
    return len(year_lib.units(conn))


def _year_for_unit(unit) -> tuple[str, int] | None:
    """(mbid, year) for one unit; None when MusicBrainz could not be asked."""
    if unit.kind == "release":
        if unit.mbid:
            return enrich.mb_release_year(unit.mbid)
        return enrich.mb_search_release_year(unit.artist, unit.album)
    if unit.kind == "recording":
        if unit.mbid:
            year = enrich.mb_recording_year(unit.mbid)
            return None if year is None else (unit.mbid, year)
        return enrich.mb_search_recording_year(unit.artist, unit.title)
    # Nothing to search with (no album, artist or title): cache the dead end so the
    # follow-up loop stops counting it, and leave the album fallback in place.
    return "", 0


def run_years(conn, job_id: int, log=print) -> dict:
    """Fill the ranker's year input, one release (or lone recording) at a time.

    A whole album is one unit, so a tagged-release lookup fills every track on it.
    A compilation's tracks go through the recording instead, because the album's
    year is not the song's. A definitive miss is cached so the next refresh does not
    ask again; a failed request is not cached, so the next slice retries it. If the
    whole slice fails the job is failed and waits for the hourly retry.

    One slice, not the whole backlog: the first slice is what unlocks the analysis
    backfill, and the rest requeues so genres and analysis get a turn.
    """
    todo = year_lib.units(conn)
    total = len(todo)
    batch = todo[:max(1, config.YEARS_SLICE)]
    jobs.progress(conn, job_id, 0, len(batch))
    if not total:
        return {"units": 0, "filled": 0, "tracks": 0, "remaining": 0,
                "note": "every year is checked"}

    filled_units = filled_tracks = failures = requests = streak = 0
    aborted = False
    for i, unit in enumerate(batch, 1):
        if unit.kind != "track":  # the dead-end unit asks MusicBrainz nothing
            requests += 1
        answer = _year_for_unit(unit)
        if answer is None:
            failures += 1
            streak += 1
        else:
            streak = 0
            mbid, year = answer
            with conn:
                enrich_queries.remember_year(
                    conn, unit.key, mbid, year, int(time.time()))
                if year and unit.kind != "track":
                    track_queries.set_mbz_years(conn, unit.track_ids, year)
            if year:
                filled_units += 1
                filled_tracks += len(unit.track_ids)
        jobs.progress(conn, job_id, i, len(batch))
        if i % 20 == 0 or i == len(batch):
            log(f"years {i}/{len(batch)} units ({filled_tracks} tracks, "
                f"{filled_units} found)")
        # A provider that is down should not be hammered through the slice. A single
        # failure in a small tail is returned and retried by the next slice; five in
        # a row, or a clear majority once there are enough requests to judge, parks
        # the job for the hourly retry.
        if streak >= 5 or (requests >= 10 and failures * 2 > requests):
            aborted = True
            break

    if aborted:
        raise RuntimeError(
            f"musicbrainz unavailable: {failures} of {requests} release year "
            "lookup(s) failed")
    if filled_tracks and config.ANALYSIS:
        # Only now is it safe to build the embeddings that the old year touched.
        jobs.create(conn, "reembed")
    return {"units": len(batch), "filled": filled_units, "tracks": filled_tracks,
            "failed": failures, "remaining": len(year_lib.units(conn))}



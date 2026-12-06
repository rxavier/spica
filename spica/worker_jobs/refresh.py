"""Re-index Navidrome, prune dead analysis and rewrite the rotations."""

from __future__ import annotations

from .. import config, features, jobs, navidrome, pool


def run_refresh(conn, job_id: int, log=print) -> dict:
    """Rebuild the projection from the API and rewrite the pools."""
    jobs.progress(conn, job_id, 0, 2)
    log("refresh: indexing the library")
    indexed = navidrome.rebuild_index(conn, log=log)
    jobs.progress(conn, job_id, 1, 2)
    if indexed.failed:
        log(f"refresh: {indexed.failed} album(s) failed; keeping the analysis store")
        pruned = 0
    else:
        pruned = features.prune_library(conn)
    if pruned:
        log(f"refresh: pruned {pruned} analysis row(s) for tracks that left")
    log(f"refresh: {indexed.tracks} tracks indexed, rewriting pools")
    stations = config.load_stations()
    counts = pool.write_pools(conn, stations, log=log)
    jobs.progress(conn, job_id, 2, 2)
    return {"tracks": indexed.tracks, "pools": counts, "pruned": pruned}



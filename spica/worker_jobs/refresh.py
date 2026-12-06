"""Re-index Navidrome, prune dead analysis and rewrite the rotations."""

from __future__ import annotations

from .. import config, features, jobs, navidrome, pool


def run_refresh(conn, job_id: int, log=print) -> dict:
    """Rebuild the projection from the API and rewrite the pools."""
    jobs.progress(conn, job_id, 0, 2)
    log("refresh: indexing the library")
    tracks = navidrome.rebuild_index(conn, log=log)
    jobs.progress(conn, job_id, 1, 2)
    store = features.connect(create=True)
    pruned = 0
    if store is not None:
        try:
            pruned = features.prune(conn, store)
        finally:
            store.close()
    if pruned:
        log(f"refresh: pruned {pruned} analysis row(s) for tracks that left")
    log(f"refresh: {tracks} tracks indexed, rewriting pools")
    stations = config.load_stations()
    counts = pool.write_pools(conn, stations, log=log)
    jobs.progress(conn, job_id, 2, 2)
    return {"tracks": tracks, "pools": counts, "pruned": pruned}



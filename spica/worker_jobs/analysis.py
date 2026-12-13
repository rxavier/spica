"""The AcousticBrainz feature backfill and the year-driven re-embed."""

from __future__ import annotations

import multiprocessing
import tempfile
import time
from concurrent.futures import ProcessPoolExecutor, ThreadPoolExecutor, as_completed
from pathlib import Path

from spica_analyzer import audio

from .. import config, features, jobs, subsonic
from ..queries import tags as tag_queries
from .. import tagger as tagger_module
from .. import tags as tag_store
from .. import years as year_lib


def run_reembed(conn, job_id: int, log=print) -> dict:
    """Rebuild the embeddings whose year or model changed, without the audio.

    The low-level vector is stored; only the encoder input moved. Syncing the
    feature year makes `embedding_todo` select the rows whose year changed, and a
    new model makes it select all of them. A slice is embedded per run so the
    other follow-ups still get a turn.
    """
    if not config.ANALYSIS:
        return {"updated": 0, "embedded": 0, "note": "audio analysis is off"}
    from spica_analyzer.pipeline import embed_pending

    from .. import ranker as ranker_module

    store = features.connect(create=True)
    if store is None:
        return {"updated": 0, "embedded": 0, "note": "could not open the feature store"}
    try:
        jobs.progress(conn, job_id, 0, 2)
        updated = features.sync_years(conn, store)
        directory = Path(ranker_module.fetch(config.RANKER_DIR, log=log)).resolve()
        ranker = ranker_module.Ranker.load(directory)
        model = ranker_module.model_id(directory)
        embedded = embed_pending(store, ranker, model, limit=config.ANALYSIS_SLICE)
        jobs.progress(conn, job_id, 2, 2)
        remaining = features.count_embedding_todo(store, model)
        if remaining:
            log(f"reembed: {remaining} track(s) left")
        return {"updated": updated, "embedded": embedded, "remaining": remaining}
    finally:
        store.close()


def run_retag(conn, job_id: int, log=print) -> dict:
    """Tag every feature row with the installed tagger.

    The tag version is derived from the artifact, so a new model leaves the table
    empty for the new version and this job fills it.
    """
    if not config.ANALYSIS:
        return {"tagged": 0, "note": "audio analysis is off"}
    directory = Path(tagger_module.fetch(config.TAGGER_DIR, log=log)).resolve()
    tagger = tagger_module.Tagger.load(directory)
    store = features.connect(create=True)
    if store is None:
        return {"tagged": 0, "note": "could not open the feature store"}
    try:
        version = tag_store.current_version(directory)
        jobs.progress(conn, job_id, 0, 2)
        tagged = tag_store.ensure(store, tagger, version=version,
                                  limit=config.ANALYSIS_SLICE, log=log)
        jobs.progress(conn, job_id, 1, 2)
        remaining = tag_queries.pending(store, version)
        if remaining:
            log(f"retag: {remaining} track(s) left")
        jobs.progress(conn, job_id, 2, 2)
        return {"tagged": tagged, "version": version, "remaining": remaining}
    finally:
        store.close()


# ------------------------------------------------------- audio analysis (optional)
#
# One extractor subprocess per track; the ranker encoder loads once per worker
# process. A slice, not the whole backlog: the other follow-ups should not wait
# behind a multi-hour backfill.

_ANALYZER = None
_STORE = None


def _analysis_init(binary: str, ranker_dir: str, tagger_dir: str,
                   store_path: str) -> None:
    global _ANALYZER, _STORE
    from spica_analyzer.pipeline import Analyzer

    _ANALYZER = Analyzer.build(binary=binary, ranker_dir=ranker_dir,
                               tagger_dir=tagger_dir)
    _STORE = features.connect(store_path)


def _analyze_one(analyzer, store, track_id: str, year: int, suffix: str = ""):
    with tempfile.TemporaryDirectory() as tmp:
        path = Path(tmp) / (f"track.{suffix}" if suffix else "track")
        subsonic.download(track_id, path)
        return analyzer.analyze(store, {"id": track_id, "year": year},
                                audio.prepare_audio(path, suffix))


def _analysis_task(track_id: str, year: int, suffix: str):
    """One track in a worker process: fetch the audio, analyse it, store it."""
    return track_id, _analyze_one(_ANALYZER, _STORE, track_id, year, suffix)


def _run_tasks(tasks, submit, on_result, on_error, workers, conn, job_id, total,
               *, process_pool: bool = False, initializer=None, initargs=()):
    """Run one slice item by item, serial or pooled, reporting progress after each."""
    pooled = workers > 1 and (
        not process_pool or "fork" in multiprocessing.get_all_start_methods()
    )
    if pooled:
        executor = ProcessPoolExecutor if process_pool else ThreadPoolExecutor
        kwargs = {"max_workers": workers}
        if process_pool:
            kwargs.update(
                mp_context=multiprocessing.get_context("fork"),
                initializer=initializer,
                initargs=initargs,
            )
        with executor(**kwargs) as pool:
            futures = {pool.submit(submit, *args): args for args in tasks}
            for i, future in enumerate(as_completed(futures), 1):
                args = futures[future]
                try:
                    on_result(args, future.result())
                except Exception as exc:
                    on_error(args, exc)
                jobs.progress(conn, job_id, i, total)
        return
    for i, args in enumerate(tasks, 1):
        try:
            on_result(args, submit(*args))
        except Exception as exc:
            on_error(args, exc)
        jobs.progress(conn, job_id, i, total)


def run_analysis(conn, job_id: int, log=print) -> dict:
    """Analyse a slice: extract, classify, store features and the 256-d embedding.

    A slice, not the whole backlog: the job can run for hours, and the other
    follow-ups should get a turn. `main` requeues the leftover slice, so a backfill
    interleaves with the cheap jobs instead of starving them.

    The children write their own rows; the parent re-embeds anything whose vector
    is stale (a new model or a changed year) once the slice is done.
    """
    if not config.ANALYSIS:
        return {"tracks": 0, "note": "audio analysis is off (set SPICA_ANALYSIS=1)"}

    from spica_analyzer import extractor as extractor_module
    from spica_analyzer.pipeline import Analyzer, embed_pending
    from .. import ranker as ranker_module

    if config.EXTRACTOR_BINARY:
        binary = Path(config.EXTRACTOR_BINARY)
        if not binary.is_file():
            raise extractor_module.ExtractorError(
                f"SPICA_EXTRACTOR points to {binary}, which does not exist")
    elif not extractor_module.available(bundled=config.BUNDLED_EXTRACTOR):
        return {"tracks": 0, "note": "no extractor for this platform"}
    elif config.BUNDLED_EXTRACTOR.is_file():
        binary = config.BUNDLED_EXTRACTOR
    else:
        binary = extractor_module.fetch(config.EXTRACTOR_DIR, log=log)
    log(f"analysis: extractor {binary}")
    ranker_module.fetch(config.RANKER_DIR, log=log)
    ranker = ranker_module.Ranker.load(config.RANKER_DIR)
    model = ranker_module.model_id(config.RANKER_DIR)
    tagger_module.fetch(config.TAGGER_DIR, log=log)
    tagger = tagger_module.Tagger.load(config.TAGGER_DIR)

    store = features.connect(create=True)
    if store is None:
        return {"tracks": 0, "note": "could not open the feature store"}
    try:
        tagged = tag_store.ensure(
            store, tagger, limit=config.ANALYSIS_SLICE, log=log)
        # A track whose year the years job has not resolved waits for it: analysing
        # now would embed the album year and need a re-embed for no reason.
        pending = year_lib.pending_track_ids(conn)
        rows = features.todo(conn, store, limit=config.ANALYSIS_SLICE, skip=pending)
        total = len(rows)
        jobs.progress(conn, job_id, 0, total)
        done = failed = skipped = 0
        errors: list[str] = []
        started = time.time()

        def on_result(_args, _value) -> None:
            nonlocal done
            done += 1

        def on_error(args, exc) -> None:
            nonlocal failed, skipped
            if isinstance(exc, extractor_module.SilentAudioError):
                features.save_skip(store, args[0], str(exc))
                skipped += 1
                log(f"analysis: {args[0]}: silent audio, skipped")
                return
            failed += 1
            errors.append(str(exc))
            log(f"analysis: {args[0]}: {exc}")

        if total:
            tasks = [(row["id"], int(row["mbz_year"] or 0) or int(row["year"] or 0),
                      str(row["suffix"] or "")) for row in rows]
            workers = max(1, config.ANALYSIS_WORKERS)
            if workers > 1 and "fork" in multiprocessing.get_all_start_methods():
                _run_tasks(
                    tasks, _analysis_task, on_result, on_error, workers, conn,
                    job_id, total, process_pool=True,
                    initializer=_analysis_init,
                    initargs=(str(binary), str(config.RANKER_DIR),
                              str(config.TAGGER_DIR), str(features.store_path())),
                )
            else:
                analyzer = Analyzer.build(binary=binary,
                                          ranker_dir=config.RANKER_DIR,
                                          tagger_dir=config.TAGGER_DIR)
                for i, (track_id, year, suffix) in enumerate(tasks, 1):
                    try:
                        on_result((track_id, year, suffix),
                                  (track_id, _analyze_one(analyzer, store, track_id,
                                                          year, suffix)))
                    except Exception as exc:
                        on_error((track_id, year, suffix), exc)
                    jobs.progress(conn, job_id, i, total)

        embedded = embed_pending(store, ranker, model)
        remaining = len(features.todo(conn, store, skip=pending))
        if total and not done and failed:
            detail = errors[0] if errors else "no track could be analysed"
            raise RuntimeError(f"no track could be analysed ({failed} failed): {detail}")
        return {"tracks": done, "failed": failed, "skipped": skipped,
                "tagged": tagged, "embedded": embedded, "remaining": remaining,
                "waiting_for_years": len(pending),
                "seconds": int(time.time() - started)}
    finally:
        store.close()



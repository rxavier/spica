"""The worker: runs one queued job at a time, in its own container.

Nothing heavy happens in the picker — it only writes a row into `jobs`. This
process polls that table, claims a job, and reports progress back, so the API
stays responsive and the worker can be capped or stopped on its own.

The job is resumable: it recomputes what is still missing when it starts, so a
restart continues rather than redoing the work.

Kinds: refresh (re-index, rewrite the pools), musicbrainz (genres per artist),
years (first-release years per release, with a name search for libraries whose tags
carry no MusicBrainz id), popularity (ListenBrainz listen counts), analysis (the
AcousticBrainz feature backfill) and reembed (rebuild the embeddings whose year
changed). While idle, one tick every REFRESH_CHECK_S notices a changed library and
queues the follow-ups the new gaps call for.
"""

from __future__ import annotations

import json
import multiprocessing
import sqlite3
import sys
import tempfile
import time
from collections import Counter
from concurrent.futures import ProcessPoolExecutor, ThreadPoolExecutor, as_completed
from pathlib import Path

from . import bootstrap
from . import genres as genre_lib
from . import config, enrich, features, jobs, navidrome, pool, queue, subsonic
from . import tagger as tagger_module
from . import tags as tag_store
from . import years as year_lib
from .queries import enrichment as enrich_queries
from .queries import jobs as job_queries
from .queries import labels as label_queries
from .queries import tracks as track_queries

POLL_SECONDS = 5
# How long a failed job waits before the same kind is tried again.
RETRY_S = 3600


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


def _artists_without_mb_genres(conn) -> list[sqlite3.Row]:
    """Artists to ask MusicBrainz about, most records first.

    A row in `mb_artist_genres` is a *check*, not an answer: `genres = '[]'` says
    MusicBrainz had nothing for that artist. Counting those as done is what stops a name
    the database cannot answer for from being asked again on every refresh — the job used
    to run for eight minutes on every import, forty names at a time, finding one or two.
    The TTL brings a miss back in case the artist was edited upstream.
    """
    cutoff = int(time.time()) - config.MB_GENRES_TTL_S
    fresh = enrich_queries.fresh_mb_genre_keys(conn, cutoff)
    rows = track_queries.record_artist_counts(conn)
    return [row for row in rows if genre_lib.fold(row["artist"]) not in fresh]


def missing_musicbrainz(conn) -> int:
    """Artists to ask about, plus untagged releases that need their answer applied."""
    releases = {
        str(row["mbz_album"])
        for row in track_queries.untagged_tracks(conn)
        if row["mbz_album"]
    }
    return len(_artists_without_mb_genres(conn)) + len(releases)


def missing_popularity(conn) -> int:
    """Tracks the stations could lean on but have no figure for yet."""
    return enrich_queries.missing_popularity(conn)


def _canonical_labels(entries) -> list[str]:
    """Provider names as stored labels: genre-like, canonical, deduplicated."""
    labels: list[str] = []
    for entry in entries or []:
        name = str(entry.get("name") or "")
        if not name or not genre_lib.is_genre_like(name):
            continue
        label = genre_lib.canonical(name, operator=False)
        if label and label.casefold() not in {x.casefold() for x in labels}:
            labels.append(label)
    return labels[:3]


def _infer_from_artist(conn) -> int:
    """Copy an artist's dominant labels onto their still-untagged tracks.

    Only labels carried by at least two tracks and a quarter of the artist's
    labelled tracks: one tagged B-side is not a genre for the whole discography.
    """
    untagged = track_queries.untagged_tracks(conn)
    if not untagged:
        return 0
    counts: dict[str, Counter] = {}
    totals: dict[str, int] = {}
    for row in track_queries.artist_labels(conn):
        artist = row["artist"] or ""
        counts.setdefault(artist, Counter())[row["label"]] += int(row["c"])
        totals[artist] = totals.get(artist, 0) + int(row["c"])
    pairs: list[tuple[str, str]] = []
    filled = 0
    for row in untagged:
        artist = row["artist"] or ""
        counter = counts.get(artist)
        if not counter:
            continue
        total = totals[artist]
        labels = [label for label, count in counter.most_common(3)
                  if count >= 2 and count >= total * 0.25]
        if not labels:
            continue
        pairs.extend((row["id"], label) for label in labels)
        filled += 1
    if pairs:
        with conn:
            label_queries.insert(conn, pairs, "inferred")
    return filled


def run_musicbrainz(conn, job_id: int, log=print) -> dict:
    """Cache MusicBrainz genres per artist, then per release group, then infer.

    The artist is the first source but not the only one: a niche act can have no
    artist genres and still have them on the release group. Whatever is left is
    copied from the artist's own tagged tracks, and only then does the console have
    to be asked.
    """
    todo = _artists_without_mb_genres(conn)
    # Album titles are how a shared name gets settled: the right artist owns them.
    albums: dict[str, list[str]] = {}
    for row in track_queries.record_artist_albums(conn):
        albums.setdefault(row["artist"], []).append(row["album"])

    untagged = track_queries.untagged_tracks(conn)
    by_release: dict[str, list[str]] = {}
    for row in untagged:
        release_id = str(row["mbz_album"] or "")
        if release_id:
            by_release.setdefault(release_id, []).append(row["id"])
    cutoff = int(time.time()) - config.MB_GENRES_TTL_S
    fresh = enrich_queries.fresh_release_genre_ids(conn, cutoff)
    releases = sorted(by_release)

    total = len(todo) + len(releases)
    jobs.progress(conn, job_id, 0, total)
    found = 0
    artist_failures = 0
    for i, row in enumerate(todo, 1):
        artist = row["artist"]
        # Navidrome already knows which artist this is; the name search is what failed on
        # the hyphenated spellings and the shared names. Ask by id when it is cached.
        info = enrich.mb_artist_genres(artist, albums.get(artist, []),
                                       mbid=enrich.cached_mbid(conn, artist))
        if info is not None:
            # Written whether or not there were genres: an empty answer is a result, and
            # leaving no trace would make this job re-ask the same names indefinitely.
            with conn:
                enrich_queries.remember_mb_genres(
                    conn,
                    genre_lib.fold(artist),
                    info.get("mbid") or "",
                    json.dumps(info.get("genres") or []),
                    int(time.time()),
                )
            if info.get("genres"):
                found += 1
        else:
            artist_failures += 1
        jobs.progress(conn, job_id, i, total)
        if i % 20 == 0 or i == total:
            log(f"musicbrainz {i}/{total} ({found} with genres)")

    release_found = release_tracks = failures = 0
    for i, release_id in enumerate(releases, 1):
        cached = enrich_queries.cached_release_genres(conn, release_id)
        if cached is not None and release_id in fresh:
            # A cached answer is re-applied, not just skipped: a rebuild must not
            # leave the tracks untagged while the cache says the question is settled.
            labels = _canonical_labels(cached)
            if labels:
                with conn:
                    label_queries.insert(
                        conn,
                        [(track_id, label) for track_id in by_release[release_id]
                         for label in labels],
                        "release-group",
                    )
        else:
            entries = enrich.mb_release_genres(release_id)
            labels = []
            if entries is None:
                failures += 1
            else:
                labels = _canonical_labels(entries)
                with conn:
                    enrich_queries.remember_release_genres(
                        conn, release_id, json.dumps(entries), int(time.time()))
                    if labels:
                        label_queries.insert(
                            conn,
                            [(track_id, label) for track_id in by_release[release_id]
                             for label in labels],
                            "release-group",
                        )
        if labels:
            release_found += 1
            release_tracks += len(by_release.get(release_id) or [])
        jobs.progress(conn, job_id, len(todo) + i, total)
        if i % 10 == 0 or i == len(releases):
            log(f"musicbrainz releases {i}/{len(releases)} "
                f"({release_found} with genres)")

    if artist_failures or failures:
        raise RuntimeError(
            f"musicbrainz: {artist_failures} artist(s) and {failures} release(s) failed")
    inferred = _infer_from_artist(conn)
    if inferred:
        log(f"musicbrainz inferred {inferred} track(s) from their artist")
    return {"artists": len(todo), "found": found, "releases": len(releases),
            "release_found": release_found, "tracks_from_release": release_tracks,
            "inferred": inferred, "failed": failures}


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
    ask again; a failed request is not cached and fails the job only when nothing at
    all came back, so the hourly retry can try later.
    """
    todo = year_lib.units(conn)
    total = len(todo)
    jobs.progress(conn, job_id, 0, total)
    if not total:
        return {"units": 0, "filled": 0, "tracks": 0, "note": "every year is checked"}

    filled_units = filled_tracks = failures = 0
    for i, unit in enumerate(todo, 1):
        answer = _year_for_unit(unit)
        if answer is None:
            failures += 1
        else:
            mbid, year = answer
            with conn:
                enrich_queries.remember_year(
                    conn, unit.key, mbid, year, int(time.time()))
                if year and unit.kind != "track":
                    track_queries.set_mbz_years(conn, unit.track_ids, year)
            if year:
                filled_units += 1
                filled_tracks += len(unit.track_ids)
        jobs.progress(conn, job_id, i, total)
        if i % 20 == 0 or i == total:
            log(f"years {i}/{total} units ({filled_tracks} tracks, {filled_units} found)")
    if failures:
        # The successful units are cached, so the hourly retry asks only the
        # failures. A partial run must not leave the automatic loop stalled.
        raise RuntimeError(f"{failures} release year lookup(s) failed")
    if filled_tracks and config.ANALYSIS:
        # Only now is it safe to build the embeddings that the old year touched.
        jobs.create(conn, "reembed")
    return {"units": total, "filled": filled_units, "tracks": filled_tracks,
            "failed": failures}


def run_reembed(conn, job_id: int, log=print) -> dict:
    """Rebuild the embeddings whose year changed, without touching the audio.

    The low-level vector is stored; only the encoder input moved. Syncing the
    feature year makes `embedding_todo` select exactly those rows.
    """
    if not config.ANALYSIS:
        return {"updated": 0, "embedded": 0, "note": "audio analysis is off"}
    from spica_analyzer.pipeline import embed_pending

    from . import ranker as ranker_module

    store = features.connect(create=True)
    if store is None:
        return {"updated": 0, "embedded": 0, "note": "could not open the feature store"}
    try:
        jobs.progress(conn, job_id, 0, 2)
        updated = features.sync_years(conn, store)
        jobs.progress(conn, job_id, 1, 2)
        if not updated:
            return {"updated": 0, "embedded": 0, "note": "no year changed"}
        ranker_module.fetch(config.RANKER_DIR, log=log)
        ranker = ranker_module.Ranker.load(config.RANKER_DIR)
        embedded = embed_pending(store, ranker, ranker_module.model_id(config.RANKER_DIR))
        jobs.progress(conn, job_id, 2, 2)
        return {"updated": updated, "embedded": embedded}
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


def _id3_payload(path) -> tuple[int, bytes] | None:
    """(offset, next four bytes) after an ID3v2 tag, or None without one.

    Some FLAC files carry a stray ID3v2 tag. The extractor's metadata reader
    segfaults on them, and guessing by the ``ID3`` magic picks .mp3; the audio
    starts after the tag and is a clean FLAC.
    """
    try:
        with open(path, "rb") as fh:
            head = fh.read(10)
            if head[:3] != b"ID3":
                return None
            size = (head[6] << 21) | (head[7] << 14) | (head[8] << 7) | head[9]
            offset = 10 + size + (10 if head[5] & 0x10 else 0)
            fh.seek(offset)
            return offset, fh.read(4)
    except (OSError, IndexError):
        return None


def _copy_from(source: Path, offset: int, target: Path) -> Path:
    with open(source, "rb") as src, open(target, "wb") as dst:
        src.seek(offset)
        while True:
            block = src.read(1 << 20)
            if not block:
                break
            dst.write(block)
    return target


def _prepare_audio(path: Path, suffix: str = "") -> Path:
    """Name the temp file so the extractor can guess the demuxer.

    The stream has no filename, so the extension comes from the index or the magic
    bytes. A stray ID3v2 tag in front of a FLAC is stripped: keeping it makes the
    extractor crash in the metadata reader.
    """
    tagged = _id3_payload(path)
    if tagged is not None:
        offset, magic = tagged
        stripped = {b"fLaC": ".flac", b"OggS": ".ogg"}.get(magic)
        if stripped and 0 < offset < path.stat().st_size:
            target = path.with_name("track" + stripped)
            if target == path:  # the index already guessed the right extension
                target = path.with_name("track.clean" + stripped)
            return _copy_from(path, offset, target)
        # A normal ID3-tagged MP3: keep the tag and the .mp3 name.
        if not suffix:
            return path.rename(path.with_name("track.mp3"))
    ext = suffix or _sniff_suffix(path)
    if ext:
        return path.rename(path.with_name("track." + ext.lstrip(".")))
    return path


def _sniff_suffix(path) -> str:
    """A file extension from the magic bytes, for an index that has no suffix."""
    try:
        head = open(path, "rb").read(12)
    except OSError:
        return ""
    if head[:4] == b"fLaC":
        return ".flac"
    if head[:4] == b"OggS":
        return ".ogg"
    if head[:4] == b"RIFF" and head[8:12] == b"WAVE":
        return ".wav"
    if head[4:8] == b"ftyp":
        return ".m4a"
    if head[:3] == b"ID3" or (len(head) > 1 and head[0] == 0xFF and head[1] & 0xE0 == 0xE0):
        return ".mp3"
    if head[:4] == b"MAC ":
        return ".ape"
    if head[:4] == b"FORM":
        return ".aiff"
    if head[:4] == b"wvpk":
        return ".wv"
    return ""


def _analyze_one(analyzer, store, track_id: str, year: int, suffix: str = ""):
    with tempfile.TemporaryDirectory() as tmp:
        path = Path(tmp) / (f"track.{suffix}" if suffix else "track")
        subsonic.download(track_id, path)
        return analyzer.analyze(store, {"id": track_id, "year": year},
                                _prepare_audio(path, suffix))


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
    from . import ranker as ranker_module

    if config.EXTRACTOR_BINARY:
        binary = Path(config.EXTRACTOR_BINARY)
        if not binary.is_file():
            raise extractor_module.ExtractorError(
                f"SPICA_EXTRACTOR points to {binary}, which does not exist")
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
    """The feature backfill has work and nothing is pending for it."""
    def backlog() -> int:
        store = features.connect(readonly=True)
        if store is None:
            # No store yet: a library with playable tracks is the backlog.
            return track_queries.library_size(conn)
        try:
            pending = year_lib.pending_track_ids(conn)
            return (len(features.todo(conn, store, skip=pending))
                    + tag_store.pending(store, tag_store.VERSION))
        finally:
            store.close()

    return _due(conn, "analysis", config.ANALYSIS, backlog)


def stale_reason(conn) -> str:
    """Why the index should be rebuilt, or "" when it is current."""
    # Raises when Navidrome is unreachable; the loop logs it and retries on the next
    # tick. That is distinct from the index being current.
    status = subsonic.scan_status()
    if status.get("scanning"):
        return ""  # never index a library that is mid-scan
    have = track_queries.library_size(conn)
    theirs = int(status.get("count") or 0)
    if theirs and theirs != have:
        return f"library has {theirs} tracks, index has {have}"
    return ""


HANDLERS = {"refresh": run_refresh, "popularity": run_popularity,
            "musicbrainz": run_musicbrainz, "years": run_years,
            "analysis": run_analysis, "reembed": run_reembed}
# Refuse to start when a queued kind has no handler, rather than failing with a
# KeyError after the job has waited its turn.
if set(HANDLERS) != set(jobs.KINDS):
    raise RuntimeError(
        f"job handlers and kinds disagree: {sorted(set(HANDLERS) ^ set(jobs.KINDS))}"
    )

# The follow-ups worth queueing when the index changes, in the order they matter:
# the year is the ranker's input and gates analysis, genres decide what a station may
# play, and the rest are cheap extras. MusicBrainz fills both, one job kind each.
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


def queue_followups(conn: sqlite3.Connection, seen: dict[str, int]) -> bool:
    """Queue the cheap jobs the index's gaps call for. True if one was queued.

    `seen` is the backlog this process last looked at. A track with no figure on any
    provider never gets one, so the rule is "the backlog grew since last time", not
    "there is a backlog" — otherwise the same unfillable gaps are retried forever.
    """
    for kind, counter, label in FOLLOWUPS:
        try:
            missing = counter(conn)
        except Exception as exc:
            print(f"{kind}: could not count the backlog: {exc}", flush=True)
            continue
        if (missing and missing > seen.get(kind, -1)) or _retry_due(conn, kind):
            seen[kind] = missing
            print(f"{missing} {label} — queueing", flush=True)
            jobs.create(conn, kind)
            return True
        seen[kind] = missing
    if _analysis_due(conn):
        print("audio analysis backlog — queueing", flush=True)
        jobs.create(conn, "analysis")
        return True
    return False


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
    print(f"worker ready — polling for jobs every {POLL_SECONDS}s", flush=True)
    last_check = 0.0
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
        try:
            job = jobs.claim(conn)
        except sqlite3.Error as exc:
            # A locked database must not take the worker down with it: the job it
            # was about to claim is still queued, and the next pass will get it.
            print(f"could not claim a job: {exc}", flush=True)
            time.sleep(POLL_SECONDS)
            continue
        if not job:
            # Nothing queued. Every REFRESH_CHECK_S, notice whether the library
            # changed and whether the gaps that follow changed with it. Doing this
            # on a timer instead of every poll keeps two whole-library scans off the
            # idle path.
            if time.time() - last_check > config.REFRESH_CHECK_S:
                last_check = time.time()
                try:
                    why = stale_reason(conn)
                except Exception as exc:
                    print(f"staleness check failed: {exc}", flush=True)
                    why = ""
                if why:
                    print(f"index stale ({why}) — queueing refresh", flush=True)
                    jobs.create(conn, "refresh")
                    continue
                if queue_followups(conn, seen):
                    continue
            time.sleep(POLL_SECONDS)
            continue
        kind, job_id = job["kind"], job["id"]
        print(f"job {job_id} {kind}: start", flush=True)
        try:
            result = HANDLERS[kind](conn, job_id)
            jobs.finish(conn, job_id, result)
            # The rest of the slice goes to the back of the queue, so other job kinds
            # queued in between get a turn instead of waiting behind the whole backfill.
            if kind in jobs.SLICED and (result or {}).get("remaining"):
                jobs.create(conn, kind)
            print(f"job {job_id} {kind}: done {result}", flush=True)
        except Exception as exc:  # a bad job must not kill the worker
            jobs.fail(conn, job_id, str(exc))
            print(f"job {job_id} {kind}: FAILED {exc}", flush=True)
        # The backlog just moved; let the next timer tick judge it.
        last_check = 0.0


if __name__ == "__main__":
    sys.exit(main() or 0)

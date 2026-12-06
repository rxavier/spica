"""MusicBrainz genres: artist, then release group, then the artist's own labels."""

from __future__ import annotations

import json
import sqlite3
import time
from collections import Counter

from .. import config, enrich, genres as genre_lib, jobs
from ..queries import enrichment as enrich_queries
from ..queries import labels as label_queries
from ..queries import tracks as track_queries


def _artists_without_mb_genres(conn) -> list[sqlite3.Row]:
    """Artists to ask MusicBrainz about, most records first.

    A cached empty answer counts as checked; the TTL brings a miss back.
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
        labels = genre_lib.dominant_labels(
            counter, totals[artist], min_count=2, min_share=0.25, limit=3)
        if not labels:
            continue
        pairs.extend((row["id"], label) for label in labels)
        filled += 1
    if pairs:
        with conn:
            label_queries.insert(conn, pairs, "inferred")
    return filled


def _fill_artist(conn, row, albums) -> tuple[bool, bool]:
    """Ask MusicBrainz for one artist. Returns (answered, had genres)."""
    artist = row["artist"]
    # Navidrome already knows which artist this is; the name search is what failed
    # on the hyphenated spellings and shared names. Ask by id when it is cached.
    info = enrich.mb_artist_genres(artist, albums.get(artist, []),
                                   mbid=enrich.cached_mbid(conn, artist))
    if info is None:
        return False, False
    # Written whether or not there were genres: an empty answer is a result, and
    # leaving no trace would make this job re-ask the same names indefinitely.
    with conn:
        enrich_queries.remember_mb_genres(
            conn, genre_lib.fold(artist), info.get("mbid") or "",
            json.dumps(info.get("genres") or []), int(time.time()))
    return True, bool(info.get("genres"))


def _mb_pending(conn) -> int:
    """Units the next slice can still act on.

    An uncached artist or release needs a request. A fresh cached release whose
    tracks are untagged still needs its labels re-applied (the rebuild case), so it
    counts too; a cached miss has nothing to apply and does not keep the job alive.
    """
    cutoff = int(time.time()) - config.MB_GENRES_TTL_S
    fresh = enrich_queries.fresh_release_genre_ids(conn, cutoff)
    cached = enrich_queries.release_genres_by_id(conn)
    releases: set[str] = set()
    for row in track_queries.untagged_tracks(conn):
        release_id = str(row["mbz_album"] or "")
        if not release_id:
            continue
        if release_id not in fresh or _canonical_labels(cached.get(release_id)):
            releases.add(release_id)
    return len(_artists_without_mb_genres(conn)) + len(releases)


def _fill_release(conn, release_id: str, track_ids,
                  fresh) -> tuple[bool, list[str], bool]:
    """Apply or fetch one release group's genres.

    Returns ``(answered, labels, requested)``; a fresh cached answer is re-applied
    without a request.
    """
    cached = enrich_queries.cached_release_genres(conn, release_id)
    if cached is not None and release_id in fresh:
        # A cached answer is re-applied, not just skipped: a rebuild must not leave
        # the tracks untagged while the cache says the question is settled.
        labels = _canonical_labels(cached)
        if labels:
            with conn:
                label_queries.insert(
                    conn,
                    [(track_id, label) for track_id in track_ids for label in labels],
                    "release-group")
        return True, labels, False

    entries = enrich.mb_release_genres(release_id)
    if entries is None:
        return False, [], True
    labels = _canonical_labels(entries)
    with conn:
        enrich_queries.remember_release_genres(
            conn, release_id, json.dumps(entries), int(time.time()))
        if labels:
            label_queries.insert(
                conn,
                [(track_id, label) for track_id in track_ids for label in labels],
                "release-group")
    return True, labels, True


def run_musicbrainz(conn, job_id: int, log=print) -> dict:
    """Cache MusicBrainz genres per artist, then per release group, then infer.

    The artist is the first source but not the only one: a niche act can have no
    artist genres and still have them on the release group. Whatever is left is
    copied from the artist's own tagged tracks, once the provider pass is done.

    One slice per job: an artist or a release is a unit, so the first analysis
    slices can run between the MusicBrainz slices instead of waiting hours.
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

    work: list[tuple[str, object]] = [("artist", row) for row in todo]
    work += [("release", release_id) for release_id in sorted(by_release)]
    batch = work[:max(1, config.MB_SLICE)]
    jobs.progress(conn, job_id, 0, len(batch))

    found = release_found = release_tracks = 0
    artists_done = releases_done = failures = requests = streak = 0
    aborted = False
    for i, (kind, unit) in enumerate(batch, 1):
        if kind == "artist":
            artists_done += 1
            answered, had_genres = _fill_artist(conn, unit, albums)
            requested = True
        else:
            releases_done += 1
            answered, labels, requested = _fill_release(
                conn, unit, by_release[unit], fresh)
        if requested:
            requests += 1
        if not answered:
            failures += 1
            streak += 1
        else:
            streak = 0
            if kind == "artist":
                if had_genres:
                    found += 1
            elif labels:
                release_found += 1
                release_tracks += len(by_release.get(unit) or ())
        jobs.progress(conn, job_id, i, len(batch))
        if i % 20 == 0 or i == len(batch):
            log(f"musicbrainz {i}/{len(batch)} units ({found} artists, "
                f"{release_found} releases with genres)")
        # A provider that is down should not be hammered through the whole slice:
        # five tries in a row with no answer, or a clear majority failing once there
        # are enough requests to judge, parks the job for the hourly retry. A single
        # failure in a small tail is kept in the result and retried by the next slice.
        if streak >= 5 or (requests >= 10 and failures * 2 > requests):
            aborted = True
            break

    if aborted:
        raise RuntimeError(
            f"musicbrainz unavailable: {failures} of {requests} lookup(s) failed")

    remaining = _mb_pending(conn)
    inferred = 0
    if not remaining:
        inferred = _infer_from_artist(conn)
        if inferred:
            log(f"musicbrainz inferred {inferred} track(s) from their artist")
    return {"artists": artists_done, "found": found, "releases": releases_done,
            "release_found": release_found, "tracks_from_release": release_tracks,
            "inferred": inferred, "failed": failures, "remaining": remaining}

"""MusicBrainz genres: artist, then release group, then the artist's own labels."""

from __future__ import annotations

import json
import time
from collections import Counter

from .. import config, enrich, genres as genre_lib, jobs
from ..queries import enrichment as enrich_queries
from ..queries import labels as label_queries
from ..queries import tracks as track_queries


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



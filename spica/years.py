"""First-release years: the work the years job fills, and the analysis gate.

The ranker's year input is a MusicBrainz first-release year, with the album year as
the fallback. One lookup covers a whole release, so the job works in *units*:

    release:<release-mbid>            a tagged release id, one call per album
    release-name:<artist>|<album>     the same, resolved by name search
    recording:<recording-mbid>        a compilation track, or a track with no album
    recording-name:<artist>|<title>   the same, resolved by name search
    track:<id>                        nothing to search with

A unit is done when `year_lookups` has a fresh row, whether it found a year or not:
a miss is an answer, or the same unfindable record is asked again on every refresh.

The gate reads the same table. While units are still pending and the share of tracks
with a first-release year is under the floor, an embedding would bake in the album
year, so the worker does not queue analysis. Once the job has tried everything, the
gate opens even if some years are unknown: the encoder has a `known` input for that.
"""

from __future__ import annotations

import math
import time
from dataclasses import dataclass

from . import config, genres
from .queries import enrichment as enrich_queries
from .queries import tracks as track_queries


@dataclass(frozen=True)
class Unit:
    """One MusicBrainz question: a release, a lone recording, or a dead end."""

    kind: str          # "release", "recording" or "track"
    key: str           # the year_lookups key
    mbid: str          # known MusicBrainz id; empty when a search is needed
    artist: str
    album: str
    title: str
    track_ids: tuple[str, ...]


def _unit_for(row) -> tuple[str, str, str]:
    """(kind, cache key, known mbid) for a track that needs a year."""
    album = (row["album"] or "").strip()
    artist = (row["artist"] or "").strip()
    record_artist = (row["album_artist"] or artist).strip()
    album_mbid = (row["mbz_album"] or "").strip()
    recording_mbid = (row["mbz_recording"] or "").strip()
    if album_mbid:
        return "release", f"release:{album_mbid}", album_mbid
    # A compilation's release year is not the song's year, so its tracks go through
    # the recording instead of the album. A normal album shares the track artist.
    if album and record_artist and genres.fold(record_artist) == genres.fold(artist):
        return ("release",
                f"release-name:{genres.fold(record_artist)}|{genres.fold(album)}", "")
    if recording_mbid:
        return "recording", f"recording:{recording_mbid}", recording_mbid
    title = (row["title"] or "").strip()
    if artist and title:
        return ("recording",
                f"recording-name:{genres.fold(artist)}|{genres.fold(title)}", "")
    return "track", f"track:{row['id']}", ""


def units(conn) -> list[Unit]:
    """Every lookup the years job still has to make, largest group first."""
    cutoff = time.time() - config.MB_YEARS_TTL_S
    fresh = enrich_queries.fresh_year_keys(conn, cutoff)
    groups: dict[str, dict] = {}
    for row in track_queries.tracks_missing_year(conn):
        kind, key, mbid = _unit_for(row)
        if key in fresh:
            continue
        group = groups.get(key)
        if group is None:
            group = groups[key] = {
                "kind": kind,
                "key": key,
                "mbid": mbid,
                "artist": (row["artist"] or "").strip(),
                "album": (row["album"] or "").strip(),
                "title": (row["title"] or "").strip(),
                "track_ids": [],
            }
        group["track_ids"].append(row["id"])
    ordered = sorted(groups.values(), key=lambda g: (-len(g["track_ids"]), g["key"]))
    return [
        Unit(**{**group, "track_ids": tuple(group["track_ids"])})
        for group in ordered
    ]


def pending_track_ids(conn) -> set[str]:
    """Tracks the years job has not looked up yet: not ready to be embedded."""
    return {track_id for unit in units(conn) for track_id in unit.track_ids}


def status(conn) -> dict:
    """The library page's year numbers, and whether automatic analysis may run."""
    counts = track_queries.year_counts(conn)
    total = counts["total"]
    pending = len(units(conn))
    share = counts["first"] / total if total else 0.0
    return {
        "known": counts["first"],
        "fallback": counts["fallback"],
        "unknown": counts["unknown"],
        "total": total,
        "percent": math.floor(counts["first"] * 1000.0 / total) / 10 if total else 0.0,
        "pending": pending,
        "paused": bool(pending and total and share < config.YEAR_COVERAGE_FLOOR),
        "floor": int(config.YEAR_COVERAGE_FLOOR * 100),
    }


def paused(conn) -> bool:
    """True while the years job still has work and coverage is under the floor."""
    return status(conn)["paused"]


__all__ = ["Unit", "paused", "pending_track_ids", "status", "units"]

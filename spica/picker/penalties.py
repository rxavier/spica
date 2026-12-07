"""Score penalties for recently repeated genres, years and artists.

Three independent station toggles. When one is on, every candidate's ranker
logit is reduced by its recent repetition:

    genre/year: weight × count_in_window(key) / REPEAT_WINDOW
    artist:     weight × max(0, count_in_window(artist) - 1)

The artist term is count-based because that is the rotation the guards expose:
an artist that already appeared twice should be pushed harder than one that
appeared once, and the first appearance should cost nothing. Genre and year use
a share of the window, so a broad station is not flattened by its own breadth.

Nothing is removed and no seats are reserved: the ranker still decides, and the
hard guards (the current track plus the last 40 picks, the current artist plus the last
11 picked artists, album adjacency) are unchanged.
The year axis uses equal-population buckets of the station's own years, not
calendar decades, so a small or narrow library still gets meaningful slices.
"""

from __future__ import annotations

import bisect
from collections import Counter
from dataclasses import dataclass

import numpy as np

from .. import tags as tag_store
from ..queries import tracks as track_queries

REPEAT_WINDOW = 40

# Logit penalties. Genre/year are per share of the 40-pick window; artist is per
# repeat beyond the first. The ranker's logits spread roughly 3 over the top 32
# candidates, so these are meaningful without swamping it.
WEIGHTS = {
    "genre": 8.0,
    "year": 8.0,
    "artist": 2.0,
}

BUCKETS = 10

# The transition penalty is one axis of energy/valence jump away from the last
# aired track. Kept here with the other score modifiers so pick_next is just the
# pipeline.
TRANSITION_WEIGHT = 8.0
TRANSITION_DEADBAND = 0.15


def effective_year(row) -> int:
    """The same year the model sees: the MusicBrainz first release, then the album."""
    keys = row.keys() if hasattr(row, "keys") else ()
    mbz = row["mbz_year"] if "mbz_year" in keys else 0
    return int(mbz or 0) or int(row["year"] or 0)


@dataclass(frozen=True)
class EraBuckets:
    """Upper edges of equal-population year buckets; 0 = the lowest years."""

    edges: tuple[int, ...] = ()

    def of(self, year: int) -> int | None:
        if year <= 0 or not self.edges:
            return None
        return bisect.bisect_left(self.edges, year)

    def __bool__(self) -> bool:
        return bool(self.edges)


def era_buckets(rows, count: int = BUCKETS) -> EraBuckets:
    """Ten buckets over the station's known years, each holding about a tenth."""
    years = []
    for row in rows:
        year = effective_year(row)
        if year > 0:
            years.append(year)
    if not years:
        return EraBuckets()
    years.sort()
    edges = []
    for i in range(1, count):
        index = min(len(years) - 1, max(0, int(round(i * len(years) / count)) - 1))
        edges.append(years[index])
    return EraBuckets(tuple(sorted(set(edges))))


def enabled(station) -> tuple[str, ...]:
    """The toggles that are on, in a stable order."""
    axes = []
    if station.penalize_genre:
        axes.append("genre")
    if station.penalize_year:
        axes.append("year")
    if station.penalize_artist:
        axes.append("artist")
    return tuple(axes)


def recent_counts(lib, track_ids, buckets: EraBuckets) -> dict[str, Counter]:
    """Count genre/year bucket/artist in the recent picked ids."""
    ids = [str(track_id) for track_id in track_ids if track_id]
    rows = track_queries.tracks_by_ids(
        lib.conn, ids, "id, genre, year, mbz_year, artist")
    by_id = {row["id"]: row for row in rows}
    genres: Counter = Counter()
    years: Counter = Counter()
    artists: Counter = Counter()
    for track_id in ids:
        row = by_id.get(track_id)
        if row is None:
            continue
        genre = str(row["genre"] or "")
        if genre:
            genres[genre] += 1
        era = buckets.of(effective_year(row))
        if era is not None:
            years[era] += 1
        artist = str(row["artist"] or "")
        if artist:
            artists[artist] += 1
    return {"genre": genres, "year": years, "artist": artists}


def penalty_for_rows(rows, counts: dict[str, Counter], buckets: EraBuckets,
                     axes: tuple[str, ...]) -> np.ndarray:
    """One additive logit penalty per candidate row."""
    penalty = np.zeros(len(rows), dtype=np.float64)
    if not axes:
        return penalty
    window = float(REPEAT_WINDOW)
    for i, row in enumerate(rows):
        if "genre" in axes:
            genre = str(row["genre"] or "")
            if genre:
                penalty[i] += WEIGHTS["genre"] * counts["genre"].get(genre, 0) / window
        if "year" in axes:
            era = buckets.of(effective_year(row))
            if era is not None:
                penalty[i] += WEIGHTS["year"] * counts["year"].get(era, 0) / window
        if "artist" in axes:
            artist = str(row["artist"] or "")
            if artist:
                count = counts["artist"].get(artist, 0)
                penalty[i] += WEIGHTS["artist"] * max(0, count - 1)
    return penalty


def transition_penalty(rows, tag_map, recent_ids, *, weight: float = TRANSITION_WEIGHT,
                       deadband: float = TRANSITION_DEADBAND) -> np.ndarray:
    """One additive logit penalty per row for a jump from the last aired track."""
    penalty = np.zeros(len(rows), dtype=np.float64)
    if not tag_map:
        return penalty
    recent = None
    for track_id in reversed(list(recent_ids)):
        if track_id in tag_map:
            recent = tag_map[track_id]
            break
    if recent is None:
        return penalty
    energy = tag_store.TARGET["energy"]
    valence = tag_store.TARGET["valence"]
    for i, row in enumerate(rows):
        tags = tag_map.get(row["id"])
        if tags is None:
            continue
        jump = max(abs(float(tags[energy]) - float(recent[energy])),
                   abs(float(tags[valence]) - float(recent[valence])))
        penalty[i] = weight * max(0.0, jump - deadband)
    return penalty


__all__ = ["REPEAT_WINDOW", "WEIGHTS", "EraBuckets", "effective_year",
           "era_buckets", "enabled", "recent_counts", "penalty_for_rows",
           "transition_penalty"]

"""Frequency budgets for the two axes that make a station circle: top genre and era.

The unit is not "the last pick": a genre or era is only over budget after it appears
often enough in a window. Two effects are possible:

- ``pause``: an over-budget key is not offered at all until it falls back under the
  trigger (the window slides as other keys play);
- ``capped``: everything is scored, but the top-k may seat only a capped share of an
  over-budget key. The ranker still picks the best of every key; the dominant one
  just has fewer seats.

Eras are equal-population buckets of the station's own known years, not calendar
decades: a 1955-1965 library and a 2008-2012 library both get ten meaningful slices.
A track's top genre is ``tracks.genre``, the first canonical label from its file
tags; the station matcher still uses the full label set.
"""

from __future__ import annotations

import bisect
import math
from collections import Counter
from dataclasses import dataclass

from ..queries import tracks as track_queries

GENRE = "genre"
ERA = "era"
BUCKETS = 10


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


def keys_for_rows(rows, buckets: EraBuckets) -> list[tuple[str, int | None]]:
    return [(str(row["genre"] or ""), buckets.of(effective_year(row))) for row in rows]


def recent_keys(lib, track_ids, buckets: EraBuckets) -> list[tuple[str, int | None]]:
    """(top genre, era) for the recent history ids, oldest first."""
    ids = [str(track_id) for track_id in track_ids if track_id]
    rows = track_queries.tracks_by_ids(
        lib.conn, ids, "id, genre, year, mbz_year")
    by_id = {row["id"]: row for row in rows}
    out: list[tuple[str, int | None]] = []
    for track_id in ids:
        row = by_id.get(track_id)
        if row is None:
            out.append(("", None))
        else:
            out.append((str(row["genre"] or ""), buckets.of(effective_year(row))))
    return out


@dataclass(frozen=True)
class Budget:
    """The keys currently over budget, and what to do about them."""

    genres: frozenset[str] = frozenset()
    eras: frozenset[int] = frozenset()
    mode: str = "off"

    def __bool__(self) -> bool:
        return bool(self.genres or self.eras)

    def over(self, key: tuple[str, int | None]) -> bool:
        genre, era = key
        return bool(genre and genre in self.genres) or (
            era is not None and era in self.eras)

    def labels(self) -> tuple[str, ...]:
        out = [f"{GENRE}:{name}" for name in sorted(self.genres)]
        out += [f"{ERA}:{index}" for index in sorted(self.eras)]
        return tuple(out)


def budgets(recent: list[tuple[str, int | None]], station) -> Budget:
    """Keys at or above the trigger in the last ``variety_window`` picks."""
    if station.variety_mode == "off":
        return Budget()
    window = max(1, station.variety_window)
    recent = recent[-window:]
    need = max(1, math.ceil(station.variety_trigger * window))
    genres = Counter(key[0] for key in recent if key[0])
    eras = Counter(key[1] for key in recent if key[1] is not None)
    return Budget(
        genres=frozenset(name for name, count in genres.items() if count >= need),
        eras=frozenset(index for index, count in eras.items() if count >= need),
        mode=station.variety_mode,
    )

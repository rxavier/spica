"""Relative popularity: a track's rank among its artist's own tracks.

A station can set a percentile band (`min_popularity` .. `max_popularity`). The rank
is computed inside the artist, not across the library, so a niche act's best song is
not filtered out for being less played than a mainstream one.

Some artists are not worth ranking: fewer than five figures, a ceiling below a
hundred plays, or half the tracks at zero. Those are left alone — every track of
that artist passes the band. The same happens when the band would empty the
station: a filter that removes everything is worse than no filter.

ListenBrainz is the only source. The Last.fm fallback used a different scale and is
gone; a track with no figure (usually no recording MBID) is unknown and passes.
"""

from __future__ import annotations

from .queries import tracks as track_queries

MIN_TRACKS = 5
MIN_CEILING = 100
MAX_ZERO_SHARE = 0.5


def _percentiles(items: list[tuple[str, int]]) -> dict[str, float]:
    """Track id -> percentile within the artist: 0 least played, 100 most.

    Ties share the average position of their group, so a pile of zero-play tracks
    sits together at the bottom instead of being spread over a fake range.
    """
    total = len(items)
    if total < 2:
        return {track_id: 50.0 for track_id, _ in items}
    ordered = sorted(items, key=lambda item: item[1])
    out: dict[str, float] = {}
    i = 0
    while i < total:
        j = i
        while j + 1 < total and ordered[j + 1][1] == ordered[i][1]:
            j += 1
        percentile = 100.0 * ((i + j) / 2.0) / (total - 1)
        for k in range(i, j + 1):
            out[ordered[k][0]] = percentile
        i = j + 1
    return out


def profiles(conn) -> dict[str, float]:
    """Track id -> relative percentile, only for artists worth ranking."""
    by_artist: dict[str, list[tuple[str, int]]] = {}
    for row in track_queries.listenbrainz_popularity(conn):
        by_artist.setdefault(row["artist"] or "", []).append(
            (row["id"], int(row["playcount"] or 0)))
    out: dict[str, float] = {}
    for items in by_artist.values():
        count = len(items)
        ceiling = max(value for _, value in items)
        zeros = sum(1 for _, value in items if value == 0)
        if (count < MIN_TRACKS or ceiling < MIN_CEILING
                or zeros / count >= MAX_ZERO_SHARE):
            continue
        out.update(_percentiles(items))
    return out


def band(station) -> tuple[int, int] | None:
    """The station's percentile band, or None when it is off or a no-op."""
    low = 0 if station.min_popularity is None else int(station.min_popularity)
    high = 100 if station.max_popularity is None else int(station.max_popularity)
    return None if (low, high) == (0, 100) else (low, high)


def filter_rows(conn, rows, station) -> list:
    """Keep the rows inside the station's band; ignored artists and unknown tracks pass."""
    limits = band(station)
    if limits is None or not rows:
        return rows
    low, high = limits
    rank = profiles(conn)
    kept = []
    for row in rows:
        percentile = rank.get(row["id"])
        if percentile is None or low <= percentile <= high:
            kept.append(row)
    return kept or rows


__all__ = ["band", "filter_rows", "profiles"]

"""The station's own shape: the counts the picker's windows scale from.

The guards and penalties are not tuned to one library size. A station with sixty
artists cannot ban an artist for the same number of picks as a station with a
thousand, and a fixed repeat window is a large share of a small pool and a
rounding error in a large one. Every window is derived here from the station's
eligible rows: tracks, distinct artists, distinct years and the year span.

Nothing here is a station setting. The counts are the station's shape; the
formulas turn them into windows:

    artist_window = clamp(round(sqrt(artists)), 12, 48)
    track_window  = clamp(round(sqrt(tracks)), 48, 80)
    repeat_window = track_window
    half_life     = max(4, round(repeat_window / 3.3))
    track_repeat_window = 2 * track_window
    track_half_life     = max(4, round(track_repeat_window / 3.3))
    escape_short  = clamp(round(span / 30), 1, 2)
    escape_long   = clamp(round(span / 10), 3, 6)
    escape_radius = clamp(round(span / 6), 2, 10)
    escape_cooldown = clamp(round(artist_window / 2), 4, 12)
"""

from __future__ import annotations

import math
from dataclasses import dataclass

from .. import navidrome
from . import penalties


def _clamp(value: int, low: int, high: int) -> int:
    return max(low, min(high, value))


@dataclass(frozen=True)
class Shape:
    """The station's counts and the windows derived from them."""

    tracks: int
    artists: int
    albums: int
    years: int
    span: int
    artist_window: int
    track_window: int
    repeat_window: int
    half_life: int
    track_repeat_window: int
    track_half_life: int
    escape_short: int
    escape_long: int
    escape_radius: int
    escape_cooldown: int


def of(rows) -> Shape:
    """Derive the windows from the station's eligible rows."""
    tracks = len(rows)
    artists = {
        navidrome.name_key(
            (row["album_artist"] if "album_artist" in row.keys() else "")
            or row["artist"] or "")
        for row in rows
    }
    artists.discard("")
    albums = {row["album_id"] for row in rows if row["album_id"]}
    years = [penalties.effective_year(row) for row in rows
             if penalties.effective_year(row) > 0]
    span = max(years) - min(years) if years else 0

    artist_window = _clamp(round(math.sqrt(max(1, len(artists)))), 12, 48)
    track_window = _clamp(round(math.sqrt(max(1, tracks))), 48, 80)
    repeat_window = track_window
    half_life = max(4, round(repeat_window / 3.3))
    track_repeat_window = 2 * track_window
    track_half_life = max(4, round(track_repeat_window / 3.3))
    escape_short = _clamp(round(span / 30), 1, 2) if span else 2
    escape_long = _clamp(round(span / 10), 3, 6) if span else 6
    escape_radius = _clamp(round(span / 6), 2, 10) if span else 10
    escape_cooldown = _clamp(round(artist_window / 2), 4, 12)

    return Shape(
        tracks=tracks,
        artists=len(artists),
        albums=len(albums),
        years=len(set(years)),
        span=span,
        artist_window=artist_window,
        track_window=track_window,
        repeat_window=repeat_window,
        half_life=half_life,
        track_repeat_window=track_repeat_window,
        track_half_life=track_half_life,
        escape_short=escape_short,
        escape_long=escape_long,
        escape_radius=escape_radius,
        escape_cooldown=escape_cooldown,
    )


__all__ = ["Shape", "of"]

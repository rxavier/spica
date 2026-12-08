"""What a station's line-up selects.

A station is no longer a genre query. It is an explicit set of artist, album and
track rules:

* no include anywhere means the whole library (the default station), and
* once anything is included, only included tracks play.

Excludes subtract in both modes, and the most specific rule wins:
track > album > artist. A track-level include can therefore survive an album or
artist exclusion, and a track-level exclusion can remove one song from an
otherwise included record.

The same predicate is used by the picker, the fallback rotation and the console,
so a track the table says is playing is a track the station can actually air.
"""

from __future__ import annotations

import sqlite3

from . import config, popularity
from . import tags as tag_store
from .names import name_key
from .queries import tracks as track_queries


def _artist_key(row: sqlite3.Row) -> str:
    """The record artist's comparison key: album artist first, then track artist."""
    keys = row.keys()
    name = (row["album_artist"] if "album_artist" in keys else "") or (
        row["artist"] if "artist" in keys else "")
    return name_key(str(name or ""))


def _set(values) -> set[str]:
    return {value for value in (str(v or "").strip() for v in values or ()) if value}


def _name_set(values) -> set[str]:
    return {name_key(value) for value in _set(values)}


class Lineup:
    """The station's rules, pre-keyed for a tight per-row check."""

    __slots__ = (
        "include_artists", "exclude_artists",
        "include_albums", "exclude_albums",
        "include_tracks", "exclude_tracks",
        "has_includes",
        "year_from", "year_to", "min_duration", "max_duration",
        "min_popularity", "max_popularity", "exclude_instrumental", "tags", "pops",
    )

    def __init__(self, st: config.Station, tags=None, pops=None) -> None:
        self.include_artists = _name_set(st.include_artists)
        self.exclude_artists = _name_set(st.exclude_artists)
        self.include_albums = _set(st.include_albums)
        self.exclude_albums = _set(st.exclude_albums)
        self.include_tracks = _set(st.include_tracks)
        self.exclude_tracks = _set(st.exclude_tracks)
        self.has_includes = bool(
            self.include_artists or self.include_albums or self.include_tracks)
        self.year_from = st.year_from
        self.year_to = st.year_to
        self.min_duration = st.min_duration
        self.max_duration = st.max_duration
        self.min_popularity = st.min_popularity
        self.max_popularity = st.max_popularity
        self.exclude_instrumental = st.exclude_instrumental
        self.tags = tags or {}
        self.pops = pops or {}

    def state(self, row: sqlite3.Row) -> int:
        """1 included, -1 excluded, 0 no rule at this row's levels."""
        track_id = str(row["id"])
        if track_id in self.exclude_tracks:
            return -1
        if track_id in self.include_tracks:
            return 1
        album_id = str(row["album_id"] or "")
        if album_id in self.exclude_albums:
            return -1
        if album_id in self.include_albums:
            return 1
        artist = _artist_key(row)
        if artist in self.exclude_artists:
            return -1
        if artist in self.include_artists:
            return 1
        return 0

    def plays(self, row: sqlite3.Row) -> bool:
        state = self.state(row)
        if state < 0:
            return False
        if state == 0 and self.has_includes:
            return False
        return self._passes_cuts(row)

    def _passes_cuts(self, row: sqlite3.Row) -> bool:
        """The station's hard cuts, applied after the line-up has selected the row."""
        keys = row.keys()
        if "duration" in keys:
            duration = int(row["duration"] or 0)
            if duration:
                if self.min_duration and duration < self.min_duration:
                    return False
                if self.max_duration and duration > self.max_duration:
                    return False
        if "year" in keys:
            year = int(row["year"] or 0)
            if year:
                if self.year_from and year < self.year_from:
                    return False
                if self.year_to and year > self.year_to:
                    return False
        if self.pops and (self.min_popularity is not None
                          or self.max_popularity is not None):
            percentile = self.pops.get(str(row["id"]))
            if percentile is not None:
                if (self.min_popularity is not None
                        and percentile < self.min_popularity):
                    return False
                if (self.max_popularity is not None
                        and percentile > self.max_popularity):
                    return False
        if self.exclude_instrumental and self.tags:
            vector = self.tags.get(str(row["id"]))
            if vector is not None and tag_store.instrumental(vector):
                return False
        return True


def usable(row: sqlite3.Row) -> bool:
    """A track the station can actually air: fetchable and long enough to be music."""
    if not row["uri"]:
        return False
    keys = row.keys()
    if "duration" in keys:
        duration = int(row["duration"] or 0)
        if config.MIN_TRACK_S and duration and duration < config.MIN_TRACK_S:
            return False
    return True


def station_matcher(conn: sqlite3.Connection | None, st: config.Station,
                    by_track=None, tags=None, pops=None):
    """A predicate over playable rows: the line-up plus the station's hard cuts."""
    if tags is None and st.exclude_instrumental:
        tags = tag_store.current_map()
    if pops is None and (st.min_popularity is not None
                         or st.max_popularity is not None):
        pops = popularity.profiles(conn) if conn is not None else {}
    lineup = Lineup(st, tags=tags, pops=pops)

    def ok(row: sqlite3.Row) -> bool:
        return usable(row) and lineup.plays(row)

    return ok


def station_match(conn: sqlite3.Connection, st: config.Station,
                  matcher=None) -> tuple[list[sqlite3.Row], bool]:
    """The station's playable rows. Empty includes mean the whole library.

    The second return value used to say "rules matched nothing, whole-library
    fallback"; there is no such fallback now. A non-empty line-up that resolves to
    nothing stays empty, and the console refuses to save it.
    """
    rows = track_queries.playable_tracks(conn)
    ok = matcher if matcher is not None else station_matcher(conn, st)
    return [row for row in rows if ok(row)], False


def rows_for_station(conn: sqlite3.Connection, st: config.Station, matcher=None) -> list[sqlite3.Row]:
    return station_match(conn, st, matcher)[0]

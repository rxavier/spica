"""Lookup facade for the picker: station rows, ids, and the gain-annotated Track.

Everything comes from the index the worker rebuilt; the only other store is the
feature store, read once by the caches and never by the pick loop directly.
"""

from __future__ import annotations

import sqlite3

from .. import config, features, navidrome
from ..queries import tracks as track_queries
from . import rows as row_shapes
from .context import LibraryCaches


class Library:
    def __init__(self, conn: sqlite3.Connection) -> None:
        self.conn = conn
        self.caches = LibraryCaches(conn)

    # ------------------------------------------------------------- stations

    def station_rows(self, station: config.Station | None) -> list:
        return self.caches.station_rows(station)

    # ---------------------------------------------------------------- reads

    def by_id(self, track_id: str) -> navidrome.Track | None:
        row = track_queries.track_by_id(self.conn, track_id)
        return self.full(row) if row else None

    def by_ids(self, track_ids) -> dict[str, navidrome.Track]:
        rows = track_queries.tracks_by_ids(self.conn, list(track_ids))
        return {row["id"]: self.full(row) for row in rows}

    def artists_by_ids(self, track_ids) -> dict[str, str]:
        """Record artist per id: the album artist when set, else the track artist."""
        rows = track_queries.tracks_by_ids(
            self.conn, list(track_ids), "id, album_artist, artist")
        return {row["id"]: (row["album_artist"] or row["artist"] or "") for row in rows}

    def albums_by_ids(self, track_ids) -> dict[str, str]:
        """Album id per track id; empty when the track has no album."""
        rows = track_queries.tracks_by_ids(
            self.conn, list(track_ids), "id, album_id")
        return {row["id"]: row["album_id"] or "" for row in rows}

    def replay_gain(self, track_id: str) -> float | None:
        store = self.caches.feature_store()
        if store is None:
            return None
        try:
            feature = features.get(store, track_id)
        except Exception:  # noqa: BLE001 - an old schema means no gain
            return None
        return feature.replay_gain if feature else None

    def full(self, row: sqlite3.Row) -> navidrome.Track:
        return row_shapes.full(row, self.replay_gain(row["id"]))

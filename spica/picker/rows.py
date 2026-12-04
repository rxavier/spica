"""How a row becomes the Track the mixer is handed."""

from __future__ import annotations

import sqlite3

from .. import gain, navidrome


def full(row: sqlite3.Row, replay_gain: float | None) -> navidrome.Track:
    """The full Track with its static gain, ready for the queue file."""
    keys = row.keys()
    return navidrome.Track(
        id=row["id"],
        uri=gain.annotate(row["uri"], replay_gain),
        title=row["title"],
        artist=row["artist"],
        album_artist=(row["album_artist"] if "album_artist" in keys else "") or row["artist"],
        album=row["album"],
        album_id=row["album_id"],
        track_no=row["track_no"],
        year=row["year"],
        genre=row["genre"],
        duration=row["duration"],
        mbz_album=row["mbz_album"] or "",
        mbz_recording=row["mbz_recording"] or "",
    )

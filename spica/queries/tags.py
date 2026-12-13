"""Reads and writes over the tagger table in analysis.db."""

from __future__ import annotations

import sqlite3

import numpy as np

TARGETS = ("valence", "energy", "danceability", "instrumentalness",
           "acousticness", "speechiness", "liveness", "tempo", "loudness")
COLUMNS = ", ".join(TARGETS)


def insert(conn: sqlite3.Connection, values: tuple) -> None:
    with conn:
        conn.execute(
            f"INSERT OR REPLACE INTO track_tags"
            f" (track_id, version, {COLUMNS}, tagged_at)"
            " VALUES (?,?,?,?,?,?,?,?,?,?,?,?)", values)


def insert_many(conn: sqlite3.Connection, rows) -> None:
    with conn:
        conn.executemany(
            f"INSERT OR REPLACE INTO track_tags"
            f" (track_id, version, {COLUMNS}, tagged_at)"
            " VALUES (?,?,?,?,?,?,?,?,?,?,?,?)", rows)


def for_track(conn: sqlite3.Connection, track_id: str,
              version: str) -> np.ndarray | None:
    row = conn.execute(
        f"SELECT {COLUMNS} FROM track_tags WHERE track_id = ? AND version = ?",
        (track_id, version)).fetchone()
    if row is None:
        return None
    return np.array(row, dtype=np.float32)


def by_track(conn: sqlite3.Connection, version: str) -> dict[str, np.ndarray]:
    return {
        row["track_id"]: np.array([row[name] for name in TARGETS], dtype=np.float32)
        for row in conn.execute(
            f"SELECT track_id, {COLUMNS} FROM track_tags WHERE version = ?", (version,))
    }


def pending_rows(conn: sqlite3.Connection, version: str) -> list[sqlite3.Row]:
    return conn.execute(
        "SELECT f.track_id, f.lowlevel, f.vectors FROM track_features f"
        " LEFT JOIN track_tags t ON t.track_id = f.track_id AND t.version = ?"
        " WHERE t.track_id IS NULL", (version,)).fetchall()


def pending(conn: sqlite3.Connection, version: str) -> int:
    return int(conn.execute(
        "SELECT count(*) FROM track_features f"
        " LEFT JOIN track_tags t ON t.track_id = f.track_id AND t.version = ?"
        " WHERE t.track_id IS NULL", (version,)).fetchone()[0])


__all__ = ["TARGETS", "insert", "for_track", "by_track", "pending_rows", "pending"]

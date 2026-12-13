"""Reads and writes over the Essentia feature store in analysis.db.

The extractor stays in its own module; this holds the schema and the statements.
The store is versioned twice: one version for the feature pipeline (extractor +
flattening) and one per embedding model, so a changed model re-embeds from stored
features without decoding audio again.

``track_features`` and ``track_embeddings`` live in ``analysis.db`` beside the
feature store. The old EffNet tables are not used by this pipeline.
"""

from __future__ import annotations

import os
import sqlite3

SCHEMA = """
CREATE TABLE IF NOT EXISTS feature_dims (
    kind    TEXT NOT NULL,
    name    TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    PRIMARY KEY (kind, name)
);
CREATE TABLE IF NOT EXISTS track_features (
    track_id    TEXT PRIMARY KEY,
    audio_md5   TEXT NOT NULL DEFAULT '',
    extractor   TEXT NOT NULL DEFAULT '',
    version     TEXT NOT NULL,
    lowlevel    BLOB NOT NULL,
    vectors     BLOB NOT NULL,
    replay_gain REAL,
    year        INTEGER NOT NULL DEFAULT 0,
    analyzed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS track_features_md5 ON track_features(audio_md5);
CREATE INDEX IF NOT EXISTS track_features_version ON track_features(version);
CREATE TABLE IF NOT EXISTS track_embeddings (
    track_id   TEXT PRIMARY KEY,
    model      TEXT NOT NULL,
    year       INTEGER NOT NULL DEFAULT 0,
    vector     BLOB NOT NULL,
    updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS track_embeddings_model ON track_embeddings(model);
CREATE TABLE IF NOT EXISTS analysis_skips (
    track_id   TEXT PRIMARY KEY,
    version    TEXT NOT NULL,
    reason     TEXT NOT NULL DEFAULT '',
    skipped_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS analysis_skips_version ON analysis_skips(version);
CREATE TABLE IF NOT EXISTS track_tags (
    track_id        TEXT PRIMARY KEY,
    version         TEXT NOT NULL,
    valence         REAL,
    energy          REAL,
    danceability    REAL,
    instrumentalness REAL,
    acousticness    REAL,
    speechiness     REAL,
    liveness        REAL,
    tempo           REAL,
    loudness        REAL,
    tagged_at       INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS track_tags_version ON track_tags(version);
"""

FEATURE_COLUMNS = ("track_id, audio_md5, extractor, version, lowlevel, vectors,"
                   " replay_gain, year, analyzed_at")


def ensure_schema(conn: sqlite3.Connection) -> None:
    conn.executescript(SCHEMA)
    conn.commit()


# sqlite3.Connection is not weak-referenceable. The store path and inode identify
# the file, and the connection identity makes a store recreated at the same path a
# miss even when the filesystem reuses the inode. Keyed per connection so a
# long-lived picker/worker connection still hits after the first read.
_DIMS: dict[tuple[str, int, int, str], list[str]] = {}


def _store_identity(conn: sqlite3.Connection) -> tuple[str, int, int]:
    path = store_file(conn)
    inode = 0
    if path:
        try:
            inode = os.stat(path).st_ino
        except OSError:
            inode = 0
    return path, inode, id(conn)


def store_file(conn: sqlite3.Connection) -> str:
    """The file this connection points at; '' for an in-memory database."""
    row = conn.execute("PRAGMA database_list").fetchone()
    return str(row["file"] or "") if row else ""


def dims(conn: sqlite3.Connection, kind: str) -> list[str]:
    key = (*_store_identity(conn), kind)
    names = _DIMS.get(key)
    if names is None:
        names = [row["name"] for row in conn.execute(
            "SELECT name FROM feature_dims WHERE kind = ? ORDER BY ordinal", (kind,))]
        _DIMS[key] = names
    return names


def set_dims(conn: sqlite3.Connection, kind: str, names: list[str]) -> None:
    with conn:
        conn.executemany(
            "INSERT OR IGNORE INTO feature_dims (kind, name, ordinal) VALUES (?,?,?)",
            [(kind, name, i) for i, name in enumerate(names)])
    _DIMS.pop((*_store_identity(conn), kind), None)


def insert_feature(conn: sqlite3.Connection, values: tuple) -> None:
    with conn:
        conn.execute(
            f"INSERT OR REPLACE INTO track_features ({FEATURE_COLUMNS})"
            " VALUES (?,?,?,?,?,?,?,?,?)", values)


def feature_row(conn: sqlite3.Connection, track_id: str) -> sqlite3.Row | None:
    return conn.execute(
        f"SELECT {FEATURE_COLUMNS} FROM track_features WHERE track_id = ?",
        (track_id,)).fetchone()


def row_for_md5(conn: sqlite3.Connection, md5: str, version: str) -> sqlite3.Row | None:
    return conn.execute(
        f"SELECT {FEATURE_COLUMNS} FROM track_features"
        " WHERE audio_md5 = ? AND version = ? LIMIT 1", (md5, version)).fetchone()


def feature_ids(conn: sqlite3.Connection, version: str) -> set[str]:
    return {row["track_id"] for row in conn.execute(
        "SELECT track_id FROM track_features WHERE version = ?", (version,))}


def skip_ids(conn: sqlite3.Connection, version: str) -> set[str]:
    return {row["track_id"] for row in conn.execute(
        "SELECT track_id FROM analysis_skips WHERE version = ?", (version,))}


def insert_skip(conn: sqlite3.Connection, values: tuple) -> None:
    with conn:
        conn.execute(
            "INSERT OR REPLACE INTO analysis_skips"
            " (track_id, version, reason, skipped_at) VALUES (?,?,?,?)", values)


def feature_rows(conn: sqlite3.Connection, version: str) -> list[sqlite3.Row]:
    return conn.execute(
        f"SELECT {FEATURE_COLUMNS} FROM track_features WHERE version = ?",
        (version,)).fetchall()


def feature_years(conn: sqlite3.Connection, version: str) -> list[sqlite3.Row]:
    return conn.execute(
        "SELECT track_id, year FROM track_features WHERE version = ?",
        (version,)).fetchall()


def set_years(conn: sqlite3.Connection, updates) -> None:
    if not updates:
        return
    with conn:
        conn.executemany(
            "UPDATE track_features SET year = ? WHERE track_id = ?", list(updates))


def insert_embedding(conn: sqlite3.Connection, values: tuple) -> None:
    with conn:
        conn.execute(
            "INSERT OR REPLACE INTO track_embeddings"
            " (track_id, model, year, vector, updated_at) VALUES (?,?,?,?,?)",
            values)


def replay_gains(conn: sqlite3.Connection) -> dict[str, float | None]:
    return {row["track_id"]: row["replay_gain"] for row in conn.execute(
        "SELECT track_id, replay_gain FROM track_features")}


def embedding_rows(conn: sqlite3.Connection, model: str) -> list[sqlite3.Row]:
    return conn.execute(
        "SELECT rowid, track_id, vector FROM track_embeddings"
        " WHERE model = ? ORDER BY rowid", (model,)).fetchall()


def embedding_ids(conn: sqlite3.Connection, model: str) -> set[str]:
    return {row["track_id"] for row in conn.execute(
        "SELECT track_id FROM track_embeddings WHERE model = ?", (model,))}


def count_embedding_todo(conn: sqlite3.Connection, model: str,
                         version: str) -> int:
    """How many feature rows still need an embedding (cheap: no blobs)."""
    row = conn.execute(
        "SELECT count(*) FROM track_features f"
        " LEFT JOIN track_embeddings e ON e.track_id = f.track_id"
        "   AND e.model = ? AND e.year = f.year"
        " WHERE f.version = ? AND e.track_id IS NULL", (model, version)).fetchone()
    return int(row[0]) if row else 0


def embedding_todo(conn: sqlite3.Connection, model: str,
                   version: str) -> list[sqlite3.Row]:
    """Feature rows that have no current embedding: missing, old model, old year."""
    return conn.execute(
        "SELECT f.track_id, f.lowlevel, f.vectors, f.year"
        " FROM track_features f"
        " LEFT JOIN track_embeddings e ON e.track_id = f.track_id"
        "   AND e.model = ? AND e.year = f.year"
        " WHERE f.version = ? AND e.track_id IS NULL", (model, version)).fetchall()


def stored_ids(conn: sqlite3.Connection) -> set[str]:
    """Every track id with an analysis row, across versions and skip entries."""
    ids: set[str] = set()
    for table in ("track_features", "track_embeddings", "track_tags",
                  "analysis_skips"):
        ids.update(row[0] for row in conn.execute(
            f"SELECT DISTINCT track_id FROM {table}"))
    return ids


def delete_tracks(conn: sqlite3.Connection, track_ids) -> int:
    """Delete every analysis row for a batch of tracks, in one transaction."""
    ids = list(track_ids)
    if not ids:
        return 0
    with conn:
        for table in ("track_features", "track_embeddings", "track_tags",
                      "analysis_skips"):
            conn.executemany(f"DELETE FROM {table} WHERE track_id = ?",
                             ((track_id,) for track_id in ids))
    return len(ids)

"""Reads and writes over the enrichment and popularity side tables.

These live in index.db but outlive a rebuild: artist MBIDs, tags, per-track
popularity, the MusicBrainz genre cache and the release-year cache. The provider
clients and their policies stay in `spica.enrich`/`spica.worker`.
"""

from __future__ import annotations

import json
import sqlite3


def ensure_schema(conn: sqlite3.Connection) -> None:
    conn.executescript(
        """
        CREATE TABLE IF NOT EXISTS artist_mbids (
            name TEXT PRIMARY KEY,
            mbid TEXT NOT NULL,
            source TEXT NOT NULL,
            fetched_at INTEGER
        );
        -- One row per release or recording the years job has looked up. A row with
        -- year = 0 is a *checked miss*, not an absence: without it the same unfindable
        -- record is re-asked on every refresh. `key` is the album/recording identity
        -- (MBID when the tags carry one, a folded name pair otherwise), so a lookup
        -- survives a re-index and can be matched back to the new track ids.
        -- Genre labels for a release group, same lifetime rule as the artist
        -- cache: an empty answer is remembered so the job does not ask again.
        CREATE TABLE IF NOT EXISTS mb_release_genres (
            release_id TEXT PRIMARY KEY,
            genres TEXT NOT NULL DEFAULT '[]',
            fetched_at INTEGER NOT NULL DEFAULT 0
        );
        CREATE TABLE IF NOT EXISTS year_lookups (
            key TEXT PRIMARY KEY,
            mbid TEXT NOT NULL DEFAULT '',
            year INTEGER NOT NULL DEFAULT 0,
            fetched_at INTEGER NOT NULL DEFAULT 0
        );
        """
    )
    conn.commit()


# ------------------------------------------------------------------ artist MBIDs


def cached_mbid(conn: sqlite3.Connection, name: str) -> str | None:
    row = conn.execute(
        "SELECT mbid FROM artist_mbids WHERE name = ?", (name,)
    ).fetchone()
    return row["mbid"] if row else None


def remember_mbid(
    conn: sqlite3.Connection, name: str, mbid: str, source: str, fetched_at: int
) -> None:
    conn.execute(
        "INSERT INTO artist_mbids (name, mbid, source, fetched_at) VALUES (?,?,?,?)"
        " ON CONFLICT(name) DO UPDATE SET mbid=excluded.mbid, source=excluded.source,"
        " fetched_at=excluded.fetched_at",
        (name, mbid, source, fetched_at),
    )


# ------------------------------------------------------- MusicBrainz genre cache


def mb_genre_rows(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    return conn.execute(
        "SELECT artist_key, genres FROM mb_artist_genres"
    ).fetchall()


def remember_mb_genres(
    conn: sqlite3.Connection, artist_key: str, mbid: str, genres: str, fetched_at: int
) -> None:
    conn.execute(
        "INSERT OR REPLACE INTO mb_artist_genres (artist_key, mbid, genres, fetched_at)"
        " VALUES (?,?,?,?)",
        (artist_key, mbid, genres, fetched_at),
    )


def cached_release_genres(conn: sqlite3.Connection, release_id: str) -> list[dict] | None:
    row = conn.execute(
        "SELECT genres FROM mb_release_genres WHERE release_id = ?", (release_id,)
    ).fetchone()
    return json.loads(row["genres"]) if row else None


def release_genres_by_id(conn: sqlite3.Connection) -> dict[str, list[dict]]:
    """Every cached release answer in one read, for the pending work count."""
    out: dict[str, list[dict]] = {}
    for row in conn.execute("SELECT release_id, genres FROM mb_release_genres"):
        try:
            out[row["release_id"]] = json.loads(row["genres"] or "[]")
        except ValueError:
            out[row["release_id"]] = []
    return out


def remember_release_genres(
    conn: sqlite3.Connection, release_id: str, genres: str, fetched_at: int
) -> None:
    conn.execute(
        "INSERT INTO mb_release_genres (release_id, genres, fetched_at) VALUES (?,?,?)"
        " ON CONFLICT(release_id) DO UPDATE SET genres=excluded.genres,"
        " fetched_at=excluded.fetched_at",
        (release_id, genres, fetched_at),
    )


def fresh_release_genre_ids(conn: sqlite3.Connection, cutoff: int) -> set[str]:
    return {
        row["release_id"]
        for row in conn.execute(
            "SELECT release_id FROM mb_release_genres WHERE fetched_at >= ?", (cutoff,)
        )
    }


def fresh_mb_genre_keys(conn: sqlite3.Connection, cutoff: int) -> set[str]:
    return {
        row["artist_key"]
        for row in conn.execute(
            "SELECT artist_key FROM mb_artist_genres WHERE fetched_at >= ?", (cutoff,)
        )
    }


# ------------------------------------------------------------ MusicBrainz years


def remember_year(
    conn: sqlite3.Connection, key: str, mbid: str, year: int, fetched_at: int
) -> None:
    conn.execute(
        "INSERT INTO year_lookups (key, mbid, year, fetched_at) VALUES (?,?,?,?)"
        " ON CONFLICT(key) DO UPDATE SET mbid=excluded.mbid, year=excluded.year,"
        " fetched_at=excluded.fetched_at",
        (key, mbid, int(year), fetched_at),
    )


def fresh_year_keys(conn: sqlite3.Connection, cutoff: int) -> set[str]:
    return {
        row["key"]
        for row in conn.execute(
            "SELECT key FROM year_lookups WHERE fetched_at >= ?", (cutoff,)
        )
    }


# ------------------------------------------------------------------ popularity


def popularity(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    return conn.execute(
        "SELECT track_id, playcount, source FROM track_popularity"
    ).fetchall()


def replace_popularity(conn: sqlite3.Connection, rows) -> None:
    conn.executemany(
        "INSERT OR REPLACE INTO track_popularity"
        " (track_id, playcount, users, source, fetched_at) VALUES (?,?,?,?,?)",
        rows,
    )


def missing_popularity(conn: sqlite3.Connection) -> int:
    """Playable tracks with a recording MBID and no ListenBrainz figure yet."""
    return int(
        conn.execute(
            "SELECT count(*) FROM tracks t"
            " WHERE t.uri != '' AND t.mbz_recording != '' AND NOT EXISTS"
            " (SELECT 1 FROM track_popularity p WHERE p.track_id = t.id"
            "  AND p.source = 'listenbrainz')"
        ).fetchone()[0]
    )

"""Reads over the tracks table.

Every statement that touches `tracks` for a read belongs here. Callers ask a
question ("this id", "this artist", "the whole index") and get rows back; they do
not compose SQL.
"""

from __future__ import annotations

import sqlite3

from .. import db, navidrome

def track_by_id(
    conn: sqlite3.Connection, track_id: str, columns: str = "*"
) -> sqlite3.Row | None:
    if not track_id:
        return None
    return conn.execute(
        f"SELECT {columns} FROM tracks WHERE id = ?", (track_id,)
    ).fetchone()


def tracks_by_ids(
    conn: sqlite3.Connection, ids, columns: str = "*"
) -> list[sqlite3.Row]:
    ids = [i for i in ids if i]
    if not ids:
        return []
    where, args = db.where_in("id", ids)
    return conn.execute(f"SELECT {columns} FROM tracks WHERE {where}", args).fetchall()


def set_mbz_years(conn: sqlite3.Connection, track_ids, year: int) -> int:
    """Write one first-release year to every track that does not have one yet."""
    ids = [str(track_id) for track_id in track_ids if track_id]
    written = 0
    for start in range(0, len(ids), 500):
        where, args = db.where_in("id", ids[start:start + 500])
        with conn:
            written += conn.execute(
                f"UPDATE tracks SET mbz_year = ? WHERE {where}"
                " AND (mbz_year IS NULL OR mbz_year = 0)",
                [int(year), *args]).rowcount
    return written


def tracks_missing_year(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    """Playable tracks with no first-release year yet, newest first.

    Every one is a candidate for the years job; the job groups them into releases
    (and lone recordings) so one MusicBrainz lookup fills a whole album.
    """
    return conn.execute(
        "SELECT id, artist, album_artist, album, title, mbz_album, mbz_recording"
        f" FROM tracks WHERE {db.PLAYABLE} AND (mbz_year IS NULL OR mbz_year = 0)"
        " ORDER BY fetched_at DESC, id").fetchall()


def years_by_ids(conn: sqlite3.Connection, track_ids) -> dict[str, int]:
    """The year the model will see: first release when known, album year otherwise."""
    out: dict[str, int] = {}
    ids = [str(track_id) for track_id in track_ids if track_id]
    for start in range(0, len(ids), 500):
        where, args = db.where_in("id", ids[start:start + 500])
        for row in conn.execute(
                f"SELECT id, mbz_year, year FROM tracks WHERE {where}", args):
            out[row["id"]] = int(row["mbz_year"] or 0) or int(row["year"] or 0)
    return out


def year_counts(conn: sqlite3.Connection) -> dict:
    """First-release, album-only and unknown years over the playable library."""
    row = conn.execute(
        "SELECT COUNT(*) AS total,"
        " SUM(CASE WHEN mbz_year > 0 THEN 1 ELSE 0 END) AS first,"
        " SUM(CASE WHEN IFNULL(mbz_year, 0) = 0 AND IFNULL(year, 0) > 0"
        "          THEN 1 ELSE 0 END) AS fallback,"
        " SUM(CASE WHEN IFNULL(mbz_year, 0) = 0 AND IFNULL(year, 0) = 0"
        "          THEN 1 ELSE 0 END) AS unknown"
        f" FROM tracks WHERE {db.PLAYABLE}"
    ).fetchone()
    return {key: int(row[key] or 0) for key in ("total", "first", "fallback", "unknown")}


def playable_ids(conn: sqlite3.Connection) -> set[str]:
    """Ids of tracks a station can actually fetch."""
    return {row["id"] for row in conn.execute(f"SELECT id FROM tracks WHERE {db.PLAYABLE}")}


def playable_rows(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    """Every fetchable track, newest first, for the analysis work list."""
    return conn.execute(
        "SELECT id, artist, album_artist, uri, fetched_at, duration, year, mbz_year,"
        f" suffix FROM tracks WHERE {db.PLAYABLE} ORDER BY fetched_at DESC, id").fetchall()


def library_size(conn: sqlite3.Connection, *, playable: bool = True) -> int:
    where = f" WHERE {db.PLAYABLE}" if playable else ""
    return int(conn.execute(f"SELECT count(*) FROM tracks{where}").fetchone()[0])


def untagged_tracks(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    """Playable tracks with no label, with the record artist and release MBID."""
    artist = db.artist_expr("t")
    return conn.execute(
        f"""SELECT t.id, {artist} AS artist, t.mbz_album
            FROM tracks t
            WHERE t.{db.PLAYABLE}
              AND NOT EXISTS (SELECT 1 FROM track_genres g WHERE g.track_id = t.id)
            ORDER BY t.mbz_album = '', t.album, t.track_no, t.id"""
    ).fetchall()


def artist_labels(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    """(record artist, label, track count) over the tagged library."""
    artist = db.artist_expr("t")
    return conn.execute(
        f"""SELECT {artist} AS artist, g.label AS label, COUNT(*) AS c
            FROM tracks t JOIN track_genres g ON g.track_id = t.id
            WHERE t.{db.PLAYABLE}
            GROUP BY artist, g.label"""
    ).fetchall()


def untagged_count(conn: sqlite3.Connection) -> int:
    return int(
        conn.execute(
            "SELECT COUNT(*) c FROM tracks t WHERE NOT EXISTS"
            " (SELECT 1 FROM track_genres g WHERE g.track_id = t.id)"
        ).fetchone()["c"]
    )


def album_name(conn: sqlite3.Connection, album_id: str) -> str:
    if not album_id:
        return ""
    row = conn.execute(
        "SELECT album FROM tracks WHERE album_id = ? LIMIT 1", (album_id,)
    ).fetchone()
    return (row["album"] if row else "") or ""


def album_covers(conn: sqlite3.Connection, album_ids) -> list[sqlite3.Row]:
    """Cover ids for many albums, batched so an `IN` stays bounded."""
    ids = [album_id for album_id in album_ids if album_id]
    out: list[sqlite3.Row] = []
    for start in range(0, len(ids), 400):
        where, args = db.where_in("album_id", ids[start : start + 400])
        out += conn.execute(
            f"SELECT album_id, cover_id FROM album_art WHERE {where}", args
        ).fetchall()
    return out


def album_cover(conn: sqlite3.Connection, album_id: str) -> str | None:
    if not album_id:
        return None
    row = conn.execute(
        "SELECT cover_id FROM album_art WHERE album_id = ?", (album_id,)
    ).fetchone()
    return row["cover_id"] if row else None


def all_for_index(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    """The columns `store.tracks()` needs to build its in-memory title index."""
    return conn.execute("SELECT id, title, artist, album_id FROM tracks").fetchall()


def playable_tracks(
    conn: sqlite3.Connection, columns: str = "*"
) -> list[sqlite3.Row]:
    return conn.execute(
        f"SELECT {columns} FROM tracks WHERE {db.PLAYABLE}"
    ).fetchall()


LIBRARY_COLUMNS = (
    "id, uri, title, artist, album_artist, album, album_id, track_no,"
    " year, duration, genre"
)


def library_rows(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    """Everything the station line-up browser needs, in one pass."""
    return playable_tracks(conn, LIBRARY_COLUMNS)


def record_artists(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    """Every track's id and record artist, playable or not."""
    return conn.execute(
        f"SELECT id, {db.artist_expr()} AS artist FROM tracks"
    ).fetchall()


def record_artist_counts(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    """Artists with at least one track, most tracks first."""
    artist = db.artist_expr()
    return conn.execute(
        f"SELECT {artist} AS artist, COUNT(*) c FROM tracks"
        f" WHERE {artist} != '' GROUP BY artist ORDER BY c DESC, artist"
    ).fetchall()


def record_artist_albums(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    artist = db.artist_expr()
    return conn.execute(
        f"SELECT DISTINCT {artist} AS artist, album FROM tracks WHERE album != ''"
    ).fetchall()


def tracks_missing_popularity(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    artist = db.artist_expr("t")
    return conn.execute(
        f"""SELECT t.id, {artist} AS artist, t.title, t.mbz_recording
            FROM tracks t
            WHERE t.mbz_recording != ''
              AND NOT EXISTS (SELECT 1 FROM track_popularity p
                              WHERE p.track_id = t.id AND p.source = 'listenbrainz')"""
    ).fetchall()


def listenbrainz_popularity(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    """Every playable track with a ListenBrainz figure, grouped by record artist."""
    artist = db.artist_expr("t")
    return conn.execute(
        f"""SELECT t.id, {artist} AS artist, p.playcount
            FROM tracks t JOIN track_popularity p ON p.track_id = t.id
            WHERE t.{db.PLAYABLE} AND p.source = 'listenbrainz'"""
    ).fetchall()


def artists_missing_mbid(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    artist = db.artist_expr("t")
    return conn.execute(
        f"""SELECT {artist} AS artist,
                   MIN(COALESCE(NULLIF(t.album_artist_id, ''), t.artist_id)) AS artist_id
            FROM tracks t
            LEFT JOIN artist_mbids a ON a.name = {artist}
            WHERE a.name IS NULL
              AND {artist} != ''
              AND COALESCE(NULLIF(t.album_artist_id, ''), t.artist_id) != ''
            GROUP BY artist"""
    ).fetchall()


def artists_missing_mbid_with_album(conn: sqlite3.Connection) -> list[sqlite3.Row]:
    artist = db.artist_expr("t")
    return conn.execute(
        f"""SELECT {artist} AS artist, MAX(t.mbz_album) AS album
            FROM tracks t
            LEFT JOIN artist_mbids a ON a.name = {artist}
            WHERE a.name IS NULL
              AND {artist} != ''
              AND t.mbz_album != ''
            GROUP BY artist"""
    ).fetchall()

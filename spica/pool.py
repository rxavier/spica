"""Heuristic rotation: one deterministic, human-ordered m3u per station.

Ordering rules that matter and that an LLM should never be asked to do:
  * reordered on every rebuild, so a station is not the same sequence twice,
  * stable *between* rebuilds, because the mixer reads the file from its head at
    the next start and anything shuffling underneath a listener would be worse
    than variety,
  * no two tracks from one album adjacent,
  * no artist repeat inside ARTIST_WINDOW tracks.

The rotation is the mixer's fallback, not the picker: it only matters when a
station has no pick queued, so it is a neutral shuffle under the spacing rules.
"""

from __future__ import annotations

import hashlib
import secrets
import sqlite3
import time

from . import config, features, gain, mixer, navidrome, queue, rules, subsonic
from . import tags as tag_store
from .atomic import atomic_write
from .queries import features as feature_queries
from .queries import tags as tag_queries
from .queries import tracks as track_queries

ARTIST_WINDOW = 12


def _score(station: config.Station, row: sqlite3.Row, salt: int) -> float:
    h = hashlib.blake2b(f"{station.id}|{salt}|{row['id']}".encode(), digest_size=8).hexdigest()
    return int(h, 16) / 2**64


def order(station: config.Station, rows: list[sqlite3.Row],
          salt: int | None = None, seed_artists: list[str] | None = None,
          seed_album: str = "") -> list[sqlite3.Row]:
    """A fresh random order for every rebuild.

    The salt is fresh on every rebuild: reproducibility is not wanted here, because a
    rewrite restarts the playlist from its head and a stable order would put the same
    few tracks at the top again. The file on disk is the record of what was chosen.
    """
    salt = secrets.randbits(64) if salt is None else salt
    scored = sorted(rows, key=lambda r: _score(station, r, salt))
    out: list[sqlite3.Row] = []
    # Seed the spacing rules with what actually aired, so a rebuilt rotation does
    # not open on the artist or album that just finished.
    recent_artists = list(seed_artists or [])[-ARTIST_WINDOW:]
    recent_albums = [seed_album] if seed_album else []
    # A dict keeps the scan order while allowing O(1) removal: popping from a list
    # copied the rest of the pool on every placement.
    pool = dict(enumerate(scored))
    while pool:
        for key, row in pool.items():
            if row["album_id"] in recent_albums[-1:]:
                continue
            who = row["album_artist"] or row["artist"]
            if who in recent_artists[-ARTIST_WINDOW:]:
                continue
            out.append(row)
            recent_artists.append(who)
            recent_albums.append(row["album_id"])
            del pool[key]
            break
        else:
            # Every remaining candidate is blocked: relax and take the first.
            first = next(iter(pool))
            row = pool.pop(first)
            out.append(row)
            recent_artists.append(row["album_artist"] or row["artist"])
            recent_albums.append(row["album_id"])
    return out


def _read_pool(st: config.Station) -> list[str]:
    try:
        return [line for line in st.pool_file.read_text(encoding="utf-8").splitlines() if line.strip()]
    except FileNotFoundError:
        return []


def _index_of(lines: list[str], track_id: str) -> int | None:
    """Where a track sits in the pool. Compares whole ids, not prefixes: Navidrome
    ids vary in length, so `id=abc` was matching `id=abcd` and rotating the wrong way."""
    for i, line in enumerate(lines):
        if subsonic.song_id(line) == track_id:
            return i
    return None


def _on_air_id(st: config.Station, rows) -> str:
    """The id of the track the mixer is playing, matched from its now-file stamp."""
    artist, title = queue.split_title(mixer.now_tail(st))
    if not title:
        return ""
    wanted_title = navidrome.name_key(title)
    by_title = [row for row in rows if navidrome.name_key(row["title"]) == wanted_title]
    if not by_title:
        return ""
    wanted_artist = navidrome.name_key(artist)
    exact = [row for row in by_title
             if navidrome.name_key(row["artist"]) == wanted_artist]
    chosen = exact or by_title
    return str(chosen[0]["id"]) if len(chosen) == 1 else ""


def _rewrite(st: config.Station, lines: list[str]) -> None:
    atomic_write(st.pool_file, "\n".join(lines) + "\n")


def _rotate_after(st: config.Station, track_id: str) -> bool:
    """Move the head of the pool to just past a track. True if anything moved."""
    lines = _read_pool(st)
    if len(lines) < 2:
        return False
    at = _index_of(lines, track_id)
    if at is None:
        return False
    rotated = lines[at + 1:] + lines[:at + 1]
    if rotated == lines:
        return False
    _rewrite(st, rotated)
    return True


def _rotate_to(st: config.Station, track_id: str) -> bool:
    """Move a track to the head of the pool. True if anything moved."""
    lines = _read_pool(st)
    if len(lines) < 2:
        return False
    at = _index_of(lines, track_id)
    if not at:
        return False
    rotated = lines[at:] + lines[:at]
    _rewrite(st, rotated)
    return True


def skip_past(stations: list[config.Station], track_id: str, log=print) -> None:
    """Push a track the picker just queued to the far end of the pool.

    The mixer reads the pool from its first line at the next start, and this rotates
    the list so that line is the track after the pick — the pool resumes from there
    and the pick itself is a full rotation away instead of turning up nine minutes
    later as a repeat. Nothing is dropped; the order is a loop.
    """
    if not track_id:
        return
    for st in stations:
        if _rotate_after(st, track_id):
            log(f"pool {st.id}: skipped past {track_id}")


def rewind_to(st: config.Station, track_id: str, log=print) -> bool:
    """Put a track back at the head of the pool, after its slot was taken from it.

    A request or a forced pick displaces whatever was waiting. That track never
    aired, so it should not be a rotation away — it should be next.
    """
    if not track_id:
        return False
    if _rotate_to(st, track_id):
        log(f"pool {st.id}: {track_id} is back at the head")
        return True
    return False


def resume_after_now_playing(conn, stations: list[config.Station], log=print) -> None:
    """Rotate each pool so its head follows the track actually on air.

    The ledger can lag the mixer by a poll, so prefer the now-file stamp; fall back
    to the last recorded play when the now file is gone. A reload then starts with
    the next track, not a replay of the one that is playing.
    """
    for st in stations:
        rows = rules.rows_for_station(conn, st)
        current = _on_air_id(st, rows)
        if current:
            if _rotate_after(st, current):
                log(f"pool {st.id}: resumes after the track on air")
            continue
        last = (queue.recent(st, 1) or [{}])[-1]
        if last.get("id") and _rotate_after(st, last["id"]):
            log(f"pool {st.id}: resumed after {last.get('artist')} — {last.get('title')}")


def _recent_context(conn: sqlite3.Connection, station: config.Station) -> tuple[set[str], list[str], str]:
    """The recent plays a rebuilt rotation should leave out.

    Newest first. The pool is a static loop, so this is the best moment to apply the
    same avoid window the picker uses: the tracks are left out of the list, and the first
    placed track may not be by an artist or on an album that just finished.
    """
    entries = list(reversed(queue.recent(station, max(40, ARTIST_WINDOW))))
    avoid = {str(e.get("id") or "") for e in entries[:40] if e.get("id")}
    rows = {
        row["id"]: row
        for row in track_queries.tracks_by_ids(
            conn, [str(e.get("id") or "") for e in entries],
            "id, album_artist, artist, album_id",
        )
    }
    artists: list[str] = []
    album = ""
    for entry in entries:
        row = rows.get(str(entry.get("id") or ""))
        name = (row["album_artist"] or row["artist"]) if row is not None else entry.get("artist") or ""
        if name and len(artists) < ARTIST_WINDOW:
            artists.append(name)
        if not album and row is not None and row["album_id"]:
            album = str(row["album_id"])
    return avoid, artists, album


def write_pools(conn: sqlite3.Connection, stations: list[config.Station], log=print) -> dict[str, int]:
    counts: dict[str, int] = {}
    # The feature store is global, not per-station: one read for the whole write.
    store = features.connect(readonly=True)
    gains: dict[str, float | None] = {}
    tag_map: dict = {}
    try:
        if store is not None:
            gains = feature_queries.replay_gains(store)
            if any(st.exclude_instrumental for st in stations):
                tag_map = tag_queries.by_track(store, tag_store.VERSION)
    finally:
        if store is not None:
            store.close()
    for st in stations:
        rows = rules.rows_for_station(conn, st)
        if st.exclude_instrumental and tag_map:
            kept = [r for r in rows
                    if not tag_store.instrumental(tag_map.get(r["id"]))]
            if kept:
                rows = kept
        avoid, recent_artists, last_album = _recent_context(conn, st)
        if avoid:
            kept = [r for r in rows if r["id"] not in avoid]
            # A tiny station must still have a rotation; only drop the recent
            # tracks while at least half of it is left.
            if len(kept) >= max(1, len(rows) // 2):
                rows = kept
        ordered = order(st, rows, seed_artists=recent_artists, seed_album=last_album)
        st.pool_file.parent.mkdir(parents=True, exist_ok=True)
        pairs: list[tuple[str, str]] = []
        seen: set[str] = set()
        for r in ordered:
            # The gain rides on the line as Liquidsoap's liq_amplify annotation, so
            # the fallback rotation is levelled exactly like a picker pick.
            uri = gain.annotate(r["uri"], gains.get(r["id"]))
            if r["id"] in seen:  # the same track reached twice
                continue
            seen.add(r["id"])
            pairs.append((r["id"], uri))
        # A watch reload starts at the first line: put the next track there, so the
        # one on air is not replayed.
        current = _on_air_id(st, rows)
        if current:
            for i, (track_id, _uri) in enumerate(pairs):
                if track_id == current:
                    pairs = pairs[i + 1:] + pairs[:i + 1]
                    break
        body = "\n".join(uri for _track_id, uri in pairs)
        atomic_write(st.pool_file, body + "\n")
        counts[st.id] = len(pairs)
        log(f"pool {st.id}: {len(pairs)} tracks")
    return counts

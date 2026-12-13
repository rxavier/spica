"""Heuristic rotation: one deterministic, human-ordered m3u per station.

Ordering rules that matter and that the picker should never be asked to do:
  * reordered on every rebuild, so a station is not the same sequence twice,
  * stable *between* rebuilds, because the mixer reads the file from its head at
    the next start and anything shuffling underneath a listener would be worse
    than variety,
  * no two tracks from one album adjacent,
  * no artist repeat inside the station's artist window.

The rotation is the mixer's fallback, not the picker: it only matters when a
station has no pick queued, so it is a neutral shuffle under the spacing rules.
"""

from __future__ import annotations

import hashlib
import heapq
import secrets
import sqlite3
import time

from . import config, features, gain, mixer, navidrome, queue, rules, subsonic
from . import tags as tag_store
from .atomic import atomic_write
from .queries import features as feature_queries
from .picker import shape
from .queries import tags as tag_queries
from .queries import tracks as track_queries


def _score(station: config.Station, row: sqlite3.Row, salt: int) -> float:
    h = hashlib.blake2b(f"{station.id}|{salt}|{row['id']}".encode(), digest_size=8).hexdigest()
    return int(h, 16) / 2**64


def order(station: config.Station, rows: list[sqlite3.Row],
          salt: int | None = None, seed_artists: list[str] | None = None,
          seed_album: str = "", artist_window: int | None = None) -> list[sqlite3.Row]:
    """A fresh random order for every rebuild, with the spacing rules.

    The salt is fresh on every rebuild: reproducibility is not wanted here, because a
    rewrite restarts the playlist from its head and a stable order would put the same
    few tracks at the top again. The file on disk is the record of what was chosen.

    Heaps keep the scan proportional to the number of places rather than to the whole
    pool: the next allowed row is always the cheapest score among the rows whose
    artist and album windows have expired.
    """
    salt = secrets.randbits(64) if salt is None else salt
    if artist_window is None:
        artist_window = shape.of(rows).artist_window
    scores = [_score(station, row, salt) for row in rows]
    ranked = sorted(range(len(rows)), key=lambda i: scores[i])
    seed = list(seed_artists or [])[-artist_window:]
    seed_until: dict[str, int] = {}
    for i, name in enumerate(seed):
        seed_until[name] = max(
            seed_until.get(name, 0), artist_window + 1 - len(seed) + i)
    album_until = {seed_album: 1} if seed_album else {}

    available: list[tuple[float, int]] = []
    deferred: list[tuple[int, int]] = []
    taken = [False] * len(rows)
    for index, row in enumerate(rows):
        artist = row["album_artist"] or row["artist"]
        wait = max(seed_until.get(artist, 0), album_until.get(row["album_id"], 0))
        if wait > 0:
            heapq.heappush(deferred, (wait, index))
        else:
            heapq.heappush(available, (scores[index], index))

    out: list[sqlite3.Row] = []
    last_artist: dict[str, int] = {}
    last_album: dict[str, int] = {}
    fallback = 0
    step = 0
    while len(out) < len(rows):
        while deferred and deferred[0][0] <= step:
            _, index = heapq.heappop(deferred)
            if not taken[index]:
                heapq.heappush(available, (scores[index], index))
        chosen = None
        while available:
            _, index = heapq.heappop(available)
            if taken[index]:
                continue
            row = rows[index]
            artist = row["album_artist"] or row["artist"]
            wait = max(last_artist.get(artist, -1000) + artist_window + 1,
                       last_album.get(row["album_id"], -1000) + 2)
            if wait <= step:
                chosen = index
                break
            heapq.heappush(deferred, (wait, index))
        if chosen is None:
            # Every remaining candidate is blocked: relax and take the next score.
            while fallback < len(ranked) and taken[ranked[fallback]]:
                fallback += 1
            chosen = ranked[fallback]
            fallback += 1
        row = rows[chosen]
        taken[chosen] = True
        out.append(row)
        last_artist[row["album_artist"] or row["artist"]] = step
        last_album[row["album_id"]] = step
        step += 1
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

    The next start reads the first line, so this rotates the list to start after the
    pick; the pick is then a full rotation away. Nothing is dropped.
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


def _recent_context(conn: sqlite3.Connection, station: config.Station,
                    station_shape) -> tuple[set[str], list[str], str]:
    """The recent plays a rebuilt rotation should leave out.

    Newest first. The pool is a static loop, so this is the best moment to apply the
    same avoid window the picker uses: the tracks are left out of the list, and the first
    placed track may not be by an artist or on an album that just finished.
    """
    entries = list(reversed(queue.recent(
        station, max(station_shape.track_window, station_shape.artist_window))))
    avoid = {str(e.get("id") or "")
             for e in entries[:station_shape.track_window] if e.get("id")}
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
        if name and len(artists) < station_shape.artist_window:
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
            version = tag_store.current_version_or_none()
            if version and any(st.exclude_instrumental for st in stations):
                tag_map = tag_queries.by_track(store, version)
    finally:
        if store is not None:
            store.close()
    for st in stations:
        rows = rules.rows_for_station(conn, st)
        known = rows
        st_shape = shape.of(known)
        if st.exclude_instrumental and tag_map:
            kept = [r for r in rows
                    if not tag_store.instrumental(tag_map.get(r["id"]))]
            if kept:
                rows = kept
        avoid, recent_artists, last_album = _recent_context(conn, st, st_shape)
        if avoid:
            kept = [r for r in rows if r["id"] not in avoid]
            # A tiny station must still have a rotation; only drop the recent
            # tracks while at least half of it is left.
            if len(kept) >= max(1, len(rows) // 2):
                rows = kept
        ordered = order(st, rows, seed_artists=recent_artists,
                        seed_album=last_album,
                        artist_window=st_shape.artist_window)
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
        # The current track is normally among the recent plays, so it was left
        # out of the rotation above and cannot be replayed from it. When it
        # survives (a pool too small to exclude it), put it last so a reload does
        # not start by playing it again.
        current = _on_air_id(st, known)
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

"""The library index, built from Navidrome's Subsonic API.

Navidrome is treated as a service, not as a filesystem: the index is paged out of
`getAlbumList2` + `getAlbum`, and every track is played by handing Liquidsoap a
`rest/stream?id=...` URL. Nothing here reads Navidrome's database, its storage
layout, or a mount of the music tree.

The index itself is disposable: `POST /rebuild` drops it and re-pages the library,
so a schema or API change breaks a rebuild, not the data.
"""

from __future__ import annotations

import hashlib
import sqlite3
import time
from collections import Counter, defaultdict
from dataclasses import dataclass
from pathlib import Path

from . import db
from .names import name_key
from . import genres as genre_lib
from . import subsonic
from .queries import enrichment as enrich_queries
from .queries import index as index_queries
from .queries import labels as label_queries

# A rebuild that lost albums is retried after this long instead of on the next
# check, so one transient failure does not rebuild the library every 15 minutes.
INDEX_RETRY_S = 3600


@dataclass
class Track:
    id: str
    uri: str
    title: str
    artist: str          # the credit on this track
    album: str
    album_id: str
    track_no: int
    year: int
    genre: str
    duration: int
    mbz_album: str = ""
    mbz_recording: str = ""
    album_artist: str = ""   # the record's artist: the identity everything groups by

    def as_line(self) -> str:
        return f"{self.title} — {self.artist} ({self.year or '?'})"


def connect(db_path: Path) -> sqlite3.Connection:
    db_path.parent.mkdir(parents=True, exist_ok=True)
    # The API runs picks in worker threads (asyncio.to_thread), so the handle must
    # be usable across them. Reads dominate; writes happen only on /rebuild.
    conn = db.open_db(db_path, timeout=5.0, check_same_thread=False)
    index_queries.ensure_schema(conn, db_path)
    from . import enrich, jobs

    enrich.ensure_schema(conn)
    jobs.ensure_schema(conn)
    return conn


# Fill a track's missing genre from the level above, but only when that level
# agrees strongly: the label must cover at least half the tagged tracks of the
# album (preferred) or the artist, and at most three labels are taken. These live
# in `track_genres` with source='album' or 'artist', so a real tag always wins and
# a later cleanup simply stops using the inherited ones.
GENRE_FILL_MIN_SHARE = 0.5
GENRE_FILL_MAX = 3
# ...and only when the level itself is meaningfully tagged: at least this share
# of the album's or artist's tracks must carry a real tag before anything is
# inherited from it. Without a floor a single tag on a 97-track artist
# characterises the other 87.
GENRE_FILL_MIN_COVERAGE = 0.25


def _inherited_labels(
    meta: list[tuple[str, str, str]], native: dict[str, list[str]]
) -> list[tuple[str, str, str]]:
    album_freq: dict[str, Counter] = defaultdict(Counter)
    artist_freq: dict[str, Counter] = defaultdict(Counter)
    album_tagged: Counter = Counter()
    artist_tagged: Counter = Counter()
    album_total: Counter = Counter()
    artist_total: Counter = Counter()
    for tid, album, artist in meta:
        album_total[album] += 1
        artist_total[artist] += 1
        labels = native.get(tid) or ()
        if not labels:
            continue
        album_tagged[album] += 1
        artist_tagged[artist] += 1
        for label in labels:
            album_freq[album][label] += 1
            artist_freq[artist][label] += 1

    out: list[tuple[str, str, str]] = []
    for tid, album, artist in meta:
        if native.get(tid):
            continue  # never override a real tag
        for source, freq, tagged, totals, key in (
            ("album", album_freq, album_tagged, album_total, album),
            ("artist", artist_freq, artist_tagged, artist_total, artist),
        ):
            total = tagged.get(key, 0)
            if not total:
                continue
            if total / totals[key] < GENRE_FILL_MIN_COVERAGE:
                continue  # too thinly tagged at this level to characterise it
            picks = genre_lib.dominant_labels(
                freq[key], total, min_share=GENRE_FILL_MIN_SHARE,
                limit=GENRE_FILL_MAX)
            if picks:
                out.extend((tid, label, source) for label in picks)
                break
    return out


def _tag_number(value) -> float | None:
    """A numeric ReplayGain field, or None for anything a tag parser would reject."""
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return None
    return float(value)


@dataclass(frozen=True)
class IndexResult:
    """What one API paging pass produced: tracks, albums, failures and whether
    the library content actually moved."""

    tracks: int
    albums: int
    failed: int
    changed: bool


def _library_digest(rows, labels) -> str:
    """A stable hash of what the API returned.

    ``fetched_at`` is the row index the rebuild stamps with its own clock, so it is
    skipped. Rows and labels are sorted so a changed page order is not a change.
    """
    digest = hashlib.sha256()
    for row in sorted(rows, key=lambda values: values[0]):
        content = row[:10] + row[11:]
        digest.update("\x1f".join(
            "" if value is None else str(value) for value in content).encode())
        digest.update(b"\x1e")
    for label in sorted(labels):
        digest.update("\x1f".join(map(str, label)).encode())
        digest.update(b"\x1e")
    return digest.hexdigest()


def rebuild_index(conn: sqlite3.Connection, log=print, page_error: bool = True) -> IndexResult:
    """Page the whole library out of the API and rebuild the projection."""
    now = int(time.time())
    previous = index_queries.meta(conn, "digest")
    try:
        # The mark is taken before paging: a scan that finishes mid-rebuild has a
        # newer one, so the next check runs again instead of missing its changes.
        scan_mark = str(subsonic.scan_status().get("lastScan") or "")
    except Exception:
        scan_mark = ""
    rows: list[tuple] = []
    labels: list[tuple[str, str, str]] = []
    raws: list[tuple[str, str]] = []
    meta: list[tuple[str, str, str]] = []
    native: dict[str, list[str]] = {}
    albums = 0
    failed = 0
    replaygain = 0

    album_art: list[tuple[str, str]] = []
    for album in subsonic.iter_albums():
        albums += 1
        # Subsonic serves covers under a derived id (al-<id>_<hash>), not the album
        # id: asking for the album id returns Navidrome's placeholder.
        cover = str(album.get("coverArt") or "")
        if album.get("id") and cover:
            album_art.append((str(album["id"]), cover))
        try:
            songs = subsonic.album_songs(str(album.get("id", "")))
        except Exception as exc:  # one bad album must not lose the library
            failed += 1
            if page_error:
                log(f"album {album.get('name')!r}: {exc}")
            continue
        album_artists = album.get("albumArtists") or []
        for song in songs:
            track_id = str(song.get("id") or "")
            if not track_id:
                continue
            # The record's artist, always, and the track credit only when the record
            # has none: that is what makes "L’Impératrice & Fabiana Martone" one artist
            # with the rest of the album instead of a sixth spelling of the band.
            own = (song.get("albumArtists") or album_artists or [{}])[0] or {}
            album_artist = str(
                own.get("name")
                or song.get("displayAlbumArtist")
                or album.get("displayAlbumArtist")
                or song.get("artist")
                or album.get("artist")
                or ""
            )
            album_artist_id = str(own.get("id") or song.get("artistId") or "")
            canon: list[str] = []
            seen_raw: list[str] = []
            for raw in subsonic.song_genres(song):
                name = str(raw).strip()
                if name and name.casefold() not in {x.casefold() for x in seen_raw}:
                    seen_raw.append(name)
                    raws.append((track_id, name))
                for label in genre_lib.labels_of(raw, operator=False):
                    if label.casefold() not in {x.casefold() for x in canon}:
                        canon.append(label)
            rg = song.get("replayGain")
            rg = rg if isinstance(rg, dict) else {}
            tag_gain = _tag_number(rg.get("trackGain"))
            if tag_gain is not None:
                replaygain += 1
            rows.append(
                (
                    track_id,
                    subsonic.stream_url(track_id),
                    song.get("title") or "",
                    song.get("artist") or album.get("artist") or "",
                    song.get("album") or album.get("name") or "",
                    str(song.get("albumId") or album.get("id") or ""),
                    int(song.get("track") or 0),
                    int(song.get("year") or album.get("year") or 0),
                    canon[0] if canon else "",
                    int(song.get("duration") or 0),
                    now,
                    str(album.get("musicBrainzId") or ""),
                    str(song.get("musicBrainzId") or ""),
                    str(song.get("artistId") or album.get("artistId") or ""),
                    album_artist,
                    album_artist_id,
                    name_key(album_artist),
                    tag_gain,
                    _tag_number(rg.get("trackPeak")),
                    str(song.get("suffix") or ""),
                )
            )
            native[track_id] = canon
            meta.append(
                (
                    track_id,
                    str(song.get("albumId") or album.get("id") or ""),
                    album_artist,
                )
            )
            labels.extend((track_id, label, "tag") for label in canon)

    with conn:
        index_queries.replace_tracks(conn, rows)
        labels.extend(_inherited_labels(meta, native))
        index_queries.replace_file_labels(conn, labels)
        index_queries.replace_album_art(conn, album_art)
        apply_genre_precedence(conn, log)
        merged = genre_lib.unify_spellings(conn)
        if merged:
            log(f"genres: {merged} spelling variant(s) merged")
        index_queries.replace_raw_genres(conn, raws)
        orphans = (
            index_queries.delete_orphan_track_rows(conn) if not failed else {}
        )
        digest = _library_digest(rows, labels)
        index_queries.set_meta(conn, "digest", digest)
        if scan_mark:
            # Advance the mark even when an album failed: the partial projection is
            # not pruned and a retry is scheduled below, so one unreadable album does
            # not rebuild the library on every check.
            index_queries.set_meta(conn, "last_scan", scan_mark)
        index_queries.set_meta(conn, "scan_failed", "1" if failed else "")
        index_queries.set_meta(
            conn, "scan_retry_after",
            str(int(time.time()) + INDEX_RETRY_S) if failed else "")

    by_source = Counter(row[2] for row in labels)
    log(
        f"indexed {len(rows)} tracks from {albums} albums via the API"
        + (f" ({failed} album(s) failed)" if failed else "")
        + f" — {len(labels)} genre labels "
        f"({', '.join(f'{k} {v}' for k, v in sorted(by_source.items()))})"
        f" · {replaygain} with ReplayGain"
    )
    pruned_orphans = sum(orphans.values())
    if pruned_orphans:
        details = ", ".join(
            f"{table} {count}" for table, count in sorted(orphans.items()) if count
        )
        log(f"pruned {pruned_orphans} orphan row(s) for tracks that left ({details})")
    return IndexResult(tracks=len(rows), albums=albums, failed=failed,
                       changed=digest != previous)


def labels_by_track(conn: sqlite3.Connection) -> dict[str, list[str]]:
    """Every track's canonical genre labels, in one pass."""
    return label_queries.by_track(conn)


def mb_genres_by_artist(conn: sqlite3.Connection) -> dict[str, list[dict]]:
    import json as _json

    out: dict[str, list[dict]] = {}
    for row in enrich_queries.mb_genre_rows(conn):
        try:
            entries = _json.loads(row["genres"] or "[]")
        except ValueError:
            continue
        genres = [
            {"name": e["name"], "votes": int(e.get("votes") or 0)}
            if isinstance(e, dict)
            else {"name": str(e), "votes": 0}
            for e in entries
        ]
        if genres:
            out[row["artist_key"]] = genres
    return out


def select_mb(genres: list[dict]) -> list[str]:
    """The artist's genre, singular: whatever MusicBrainz votes for most.

    Ties keep every tied name, because a tie is the data saying it cannot choose
    between them. Everything below the top is opinion that happens to have been
    entered once — an artist with 23 votes for progressive rock and 7 for art rock is
    a progressive rock artist, and carrying both made the vocabulary noise.
    """
    ranked = sorted(genres, key=lambda g: (-g["votes"], g["name"]))
    if not ranked:
        return []
    top = ranked[0]["votes"]
    return [g["name"] for g in ranked if g["votes"] == top]


def apply_genre_precedence(conn: sqlite3.Connection, log=print) -> dict:
    """One source per track, in the order the operator asked for.

    A file tag is the operator's own assertion and wins outright. Where there is no
    tag, MusicBrainz speaks next. Keeping every layer would rebuild the exact noise
    this is meant to remove.

    Runs inside the caller's transaction and never commits: it is one step of a
    rebuild, and stepping out of that transaction halfway left a partial index.
    """
    # Provider names go through the same canonicalisation as file tags, or an
    # operator merge is undone by the next rebuild that re-reads the cache.
    def _canonical_entries(entries: list[dict]) -> list[dict]:
        merged: dict[str, int] = {}
        for entry in entries:
            if not genre_lib.is_genre_like(entry["name"]):
                continue  # instrumental, atmospheric, cover — true, not a genre
            name = genre_lib.canonical(entry["name"], operator=False)
            if not name:
                continue
            merged[name] = max(merged.get(name, 0), int(entry.get("votes") or 0))
        return [{"name": name, "votes": votes} for name, votes in merged.items()]

    mb = {
        key: select_mb(_canonical_entries(vals))
        for key, vals in mb_genres_by_artist(conn).items()
    }
    mb = {key: names for key, names in mb.items() if names}

    from .queries import tracks as track_queries

    rows = track_queries.record_artists(conn)
    informed_ids: list[str] = []
    pairs: list[tuple[str, str]] = []
    # No transaction of its own: the rebuild already has one open, and opening a
    # second here committed the caller's half-written index every time it exited.
    for row in rows:
        names = mb.get(genre_lib.fold(row["artist"]))
        if not names:
            # No MusicBrainz answer: the file tag (or nothing) stands.
            continue
        # MusicBrainz is consulted for every artist it knows, file tag or not.
        informed_ids.append(row["id"])
        pairs.extend((row["id"], name) for name in names)
    if informed_ids:
        # Batched: one DELETE and one executemany for the whole rebuild, and one
        # grouped query for the file-tag count, instead of three statements per track.
        label_queries.delete_non_tag(conn, informed_ids)
        label_queries.insert(conn, pairs, "musicbrainz")
    informed = len(informed_ids)
    tagged = (
        label_queries.count_with_source(conn, "tag", informed_ids) if informed_ids else 0
    )
    # Vetoes are placed from the console, which offers the collapsed vocabulary, so a
    # refusal has to be compared the same way station matching compares labels —
    # through canonical(). A literal string match stopped biting the moment the stored
    # label was the fine one ("Electronic" vetoed, row stored as "Nu Disco").
    vetoes: dict[str, set[str]] = {}
    for row in label_queries.vetoes(conn):
        vetoes.setdefault(row["track_id"], set()).add(genre_lib.fold(genre_lib.canonical(row["label"])))
    removed = 0
    if vetoes:
        doomed = []
        for row in label_queries.all_rows(conn):
            keys = vetoes.get(row["track_id"])
            if not keys:
                continue
            if genre_lib.fold(genre_lib.canonical(row["label"])) in keys:
                doomed.append((row["track_id"], row["label"]))
        if doomed:
            removed = label_queries.delete(conn, doomed)
    if removed:
        log(f"genres: {removed} label(s) kept out by hand")
    log(f"genres: musicbrainz informed {informed} track(s), {tagged} of them also carry a file tag")
    return {"musicbrainz": informed, "with_file_tag": tagged}


def genre_report(conn: sqlite3.Connection) -> dict:
    """The operator's vocabulary plus the raw labels behind it — the console's data.

    `labels` is collapsed (one entry per rollup, with the fine labels nested under it)
    because the console exists to build stations; `raw` and `unmapped` still describe
    the library's own words, which is what a merge rule is written against.
    """
    raw = label_queries.raw_counts(conn)
    collapsed = label_queries.collapsed(conn)
    unmapped = [
        {"raw": r["genre"], "tracks": r["c"], "canonical": genre_lib.canonical(r["genre"])}
        for r in raw
        if genre_lib.explain(r["genre"])["source"] == "library"
    ]
    source_rows = label_queries.source_counts(conn)
    from .queries import tracks as track_queries

    untagged = track_queries.untagged_count(conn)
    return {
        "labels": [
            {"label": name, "tracks": entry["tracks"],
             "members": [{"label": m, "tracks": c}
                         for m, c in sorted(entry["members"].items(), key=lambda kv: (-kv[1], kv[0]))
                         if m != name]}
            for name, entry in sorted(collapsed.items(), key=lambda kv: (-kv[1]["tracks"], kv[0]))
        ],
        "raw": [{"raw": r["genre"], "tracks": r["c"], "canonical": genre_lib.canonical(r["genre"])} for r in raw],
        "unmapped": unmapped,
        "sources": {r["source"]: {"tracks": r["tracks"], "labels": r["labels"]} for r in source_rows},
        "untagged_tracks": untagged,
    }


_SOURCE_WORDS = {
    "tag": "file",
    "artist": "artist tag",
    "album": "album tag",
    "manual": "by hand",
    "musicbrainz": "musicbrainz",
    "release-group": "release group",
    "inferred": "inferred",
}


def label_explorer(conn: sqlite3.Connection, labels: list[str], limit: int = 500) -> dict:
    """Every track carrying any of these labels, each with all of its own genres
    and where each of those came from."""
    labels = [l for l in labels if l]
    if not labels:
        return {"tracks": [], "total": 0, "albums": 0}
    # The console offers collapsed names ("Electronic"), the index stores fine ones
    # ("Nu Disco"): expand what was asked for into the labels actually on the rows.
    members = label_queries.members_by_rollup(conn)
    expanded: list[str] = []
    for name in labels:
        for found in label_queries.member_labels(conn, name, members) or [name]:
            if found not in expanded:
                expanded.append(found)
    labels = expanded
    total = label_queries.explorer_total(conn, labels)
    albums = label_queries.explorer_albums(conn, labels)
    rows = label_queries.explorer_rows(conn, labels, limit)

    ids = [r["id"] for r in rows]
    by_track: dict[str, list[str]] = {}
    for g in label_queries.genres_for_tracks(conn, ids):
        words = [_SOURCE_WORDS.get(s, s) for s in (g["sources"] or "").split(",") if s]
        by_track.setdefault(g["track_id"], []).append(
            f"{g['label']} ({', '.join(words)})" if words else g["label"]
        )

    tracks = []
    for r in rows:
        item = dict(r)
        item["genres"] = sorted(by_track.get(r["id"], []), key=str.casefold)
        tracks.append(item)
    return {"tracks": tracks, "total": total, "albums": albums}

"""Templates, the station page's data, and the small helpers every route shares."""

from __future__ import annotations

import json
import os
import re
import time
from datetime import timezone, datetime
from pathlib import Path

from .. import config, features, jobs, rules
from ..atomic import atomic_write
from .. import genres as genre_lib
from .. import liqgen
from .. import icecast
from .. import ledger
from .. import mixer
from .. import queue
from .. import store
from ..queries import labels as label_queries
from ..queries import tracks as track_queries
from fastapi import HTTPException, Request
from fastapi.staticfiles import StaticFiles
from fastapi.templating import Jinja2Templates

PACKAGE = Path(__file__).resolve().parent.parent


static = StaticFiles(directory=PACKAGE / "static")


COVER_SIZE = 600  # the hero shows it up to 320px on a phone; 600 survives retina


THUMB_SIZE = 96  # the ledger renders it at 38px; 96 survives retina


ALBUM_ID = re.compile(r"^[A-Za-z0-9_-]{1,64}$")


templates = Jinja2Templates(directory=str(PACKAGE / "templates"))
# The sizes the templates ask the art route for: the hero wants the big one, a
# 38-pixel ledger stamp does not. Both have to be registered on the Jinja environment
# or every <img size=...> is a 422 and no artwork renders.
templates.env.globals["hero"] = COVER_SIZE
templates.env.globals["thumb"] = THUMB_SIZE


ART_DIR = config.STATE_DIR / "art"


def station_or_404(station_id: str) -> config.Station:
    for st in store.stations():
        if st.id == station_id:
            return st
    raise HTTPException(404, f"unknown station {station_id}")


def public_base(request: Request) -> str:
    """The address listeners use, never the proxy's http:// view of it."""
    return config.PUBLIC_URL or str(request.base_url).rstrip("/")


def station_logo_url(base: str, station) -> str:
    """One stable address per station for playlists, directories and link previews."""
    return f"{base}/logo/{station.id}.png"


def station_stream_url(base: str, station, codec: str | None = None) -> str:
    """The always-on relay URL, with the codec suffix only when it is not the default."""
    url = f"{base}/listen/{station.id}"
    if codec and codec != station.stream_set[0]:
        url += f"/{codec}"
    return url


def next_track(st) -> dict | None:
    """The track waiting for the mixer, with the fields an API wants.

    The queue label is a display string; the id behind it is the same one the
    picker wrote, so the index can answer with real metadata and a cover.
    """
    try:
        waiting = mixer.queued_ids(st)
    except Exception:
        waiting = []
    if not waiting:
        return None
    row = track_queries.track_by_id(
        store.conn(), waiting[0], "id, artist, title, album, duration"
    )
    if not row:
        return None
    return {
        "id": row["id"],
        "artist": row["artist"] or "",
        "title": row["title"] or "",
        "album": row["album"] or "",
        "album_id": store.album_for(row["id"]),
        "duration": int(row["duration"] or 0),
    }


def now_timing(st, now: dict) -> dict:
    """When the current track started, and how long it runs.

    The mixer appends to `now_file` at track start, so its mtime is the start of the
    track on air — not the 20-second ledger tick, which is written late and still
    points at the previous track in the window after a change. The ledger is the
    fallback for a station whose mixer has not stamped a file. The duration comes
    from the index; an unknown track keeps an open-ended elapsed time rather than a
    guessed duration.
    """
    started: float | None = None
    try:
        started = st.now_file.stat().st_mtime
    except OSError:
        started = None
    if started is None:
        played = queue.recent(st, 1)
        last = played[-1] if played else {}
        started = ledger.parse_stamp(last.get("t")) if last else None
    duration = 0
    track_id = str(now.get("track_id") or "")
    if track_id:
        row = track_queries.track_by_id(store.conn(), track_id, "duration")
        duration = int(row["duration"] or 0) if row else 0
    elapsed = None
    if started is not None:
        elapsed = max(0, int(time.time() - started))
        if duration:
            elapsed = min(elapsed, duration)
    return {
        "started_at": ledger.utc_stamp(started) if started is not None else "",
        "started_epoch": int(started) if started is not None else None,
        "elapsed": elapsed,
        "duration": duration,
    }


def history_items(
    st,
    limit: int = 10,
    *,
    current_track_id: str = "",
    current_started: float | None = None,
) -> list[dict]:
    """Recent airings, newest first, shaped for an API rather than a page.

    The ledger writes on its own 20-second tick, so the row for the track on air can
    be that much later than the mixer's `now_file` mtime. When the caller knows the
    current track and its real start, that row is corrected rather than making
    `started_at` and `history[0].played_at` disagree for the same airing.
    """
    rows = list(reversed(queue.recent(st, max(1, limit))))
    ids = [row.get("id") for row in rows if row.get("id")]
    known = (
        {
            row["id"]: row
            for row in track_queries.tracks_by_ids(
                store.conn(), ids, "id, album, album_id, duration"
            )
        }
        if ids
        else {}
    )
    out: list[dict] = []
    for row in rows:
        data = known.get(row.get("id", ""))
        artist, title = row.get("artist", ""), row.get("title", "")
        album_id = (data["album_id"] if data else "") or store.album_for(row.get("id", ""))
        album = (data["album"] if data else "") or ""
        duration = int(data["duration"] or 0) if data else 0
        if not album_id:
            found = store.find_track(artist, title)
            if found:
                album_id = found["album_id"]
                artist, title = found["artist"], found["title"]
        if not album and album_id:
            album = track_queries.album_name(store.conn(), album_id) or ""
        if not duration and row.get("id"):
            tr = track_queries.track_by_id(store.conn(), row["id"], "duration")
            duration = int(tr["duration"] or 0) if tr else 0
        played_at = ledger.parse_stamp(row.get("t"))
        if data and data["id"] == current_track_id and current_started is not None:
            played_at = float(current_started)
        out.append(
            {
                "id": row.get("id", ""),
                "artist": artist,
                "title": title,
                "album": album,
                "album_id": album_id,
                "duration": duration,
                "played_at": played_at,
                "played_at_iso": ledger.utc_stamp(played_at) if played_at else "",
                "source": row.get("source", ""),
                "source_label": SOURCE_LABELS.get(row.get("source", ""), row.get("source", "")),
            }
        )
    covers = store.cover_tags(row["album_id"] for row in out)
    for row in out:
        row["cover_tag"] = covers.get(row["album_id"], "0")
    return out


def api_song(row: dict, base: str) -> dict:
    """One track in the shape the JSON surfaces use, with an absolute cover URL."""
    album_id = str(row.get("album_id") or "")
    artist = str(row.get("artist") or "")
    title = str(row.get("title") or "")
    art = ""
    if album_id:
        art = f"{base}/art/{album_id}"
        tag = row.get("cover_tag")
        if tag is None:
            tag = store.cover_tag(album_id)
        if tag:
            art += f"?v={tag}"
    return {
        "id": str(row.get("id") or ""),
        "title": title,
        "artist": artist,
        "album": str(row.get("album") or ""),
        "text": " - ".join(part for part in (artist, title) if part),
        "art": art,
        "duration": int(row.get("duration") or 0),
    }


def now_playing(st, states: dict | None = None) -> dict:
    live = icecast.live_mount(states if states is not None else icecast.listen_states(), st)
    state = live[1] if live else None
    raw = ((state.title if state else "") or "").strip()
    if not raw:
        # No ICY to read: Ogg streams carry their metadata inside the stream, so a
        # FLAC-only station leaves the mount blank. The mixer stamps a file the
        # instant a track starts, which is the freshest answer for every codec —
        # the ledger below is the picker's view and lands on its own 20-second tick.
        raw = mixer.now_tail(st)
    # A station's title should be "Artist - Title". A URI here is a request line,
    # not a track title, and printing it would put a wall of credentials under the
    # cover.
    if "://" in raw:
        raw = ""
    artist, song = queue.split_title(raw)

    # Icecast rewrites punctuation ("Jane's" becomes "Jane*s"), so prefer the
    # library's own spelling when the track is known.
    found = store.find_track(artist, song)
    if found:
        artist, song = found["artist"], found["title"]
        album_id = found["album_id"]
    else:
        album_id = ""

    # history records plays, so its last entry is the track on air. It is also the
    # only witness when the mount is closed: the station keeps playing with nobody
    # listening, and Icecast has no title to give then.
    played = queue.recent(st, 1)
    last = played[-1] if played else {}

    if not raw and last:
        artist = last.get("artist", "")
        song = last.get("title", "")
        album_id = store.album_for(last.get("id", ""))
        entry = last
    else:
        # Only claim a reason when it belongs to this track.
        entry = last if last and store.norm(
            f"{last.get('artist', '')} {last.get('title', '')}"
        ) == store.norm(f"{artist} {song}") else {}

    track_id = entry.get("id") or (found["id"] if found else "")
    if not album_id and track_id:
        album_id = store.album_for(track_id)
    if not album_id and found:
        album_id = found["album_id"]

    # The loop writes the ledger on its own tick, so a track that has just started
    # may not be there yet. Ask the pick log for its source and line instead of
    # writing history from the page: two writers interleave at a track change.
    if not entry and (song or raw):
        pick = ledger.pick_for(st, str(track_id or ""), song or raw)
        if pick:
            entry = {"source": "dj", "why": pick.get("reason", "")}
        else:
            entry = {"source": "fallback_rotation", "why": ""}

    album = ""
    if album_id:
        try:
            album = track_queries.album_name(store.conn(), album_id)
        except Exception:
            album = ""

    source = str(entry.get("source") or "")
    queued = next_track(st)
    return {
        "listeners": state.listeners if state else 0,
        "title": raw,
        "artist": artist,
        "song": song,
        "album": album,
        "year": (found["year"] if found and "year" in found.keys() else "") or "",
        "queued": (
            f"{queued['artist']} — {queued['title']}" if queued else queue.queued(st)
        ),
        "queued_track": queued,
        "why": entry.get("why", ""),
        "source": source,
        "source_label": SOURCE_LABELS.get(source, source),
        "track_id": track_id,
        "album_id": album_id,
        "cover_tag": store.cover_tag(album_id),
    }


SOURCE_LABELS = {
    "dj": "Pick",
    "fallback_rotation": "Rotation",
}


def utc_display(stamp: str) -> str:
    """The server-side fallback for a time: the UTC stamp, formatted."""
    return stamp[:16].replace("T", " ") if stamp else ""


def history_of(st, limit: int = 25, now: dict | None = None) -> list[dict]:
    """Most recent first, with the cover and a flag on the track that is playing."""
    live = store.norm(f"{now.get('artist', '')} {now.get('song', '')}") if now else ""
    rows = list(reversed(queue.recent(st, limit)))
    for row in rows:
        # The ledger stores UTC; the browser rewrites this fallback to the
        # listener's own clock from the data-t stamp.
        stamp = row.get("t") or ""
        row["stamp"] = stamp
        moment = ledger.parse_stamp(stamp)
        row["clock"] = (
            datetime.fromtimestamp(moment, tz=timezone.utc).strftime("%H:%M")
            if moment is not None else ""
        )
        album_id = store.album_for(row.get("id", ""))
        # Plays that come from the mixer's own rotation carry no id, so look the
        # track up by name before giving up on the artwork.
        if not album_id:
            found = store.find_track(row.get("artist", ""), row.get("title", ""))
            if found:
                album_id = found["album_id"]
                row["artist"] = found["artist"]
                row["title"] = found["title"]
        row["album_id"] = album_id
        row["current"] = bool(live) and store.norm(f"{row.get('artist', '')} {row.get('title', '')}") == live
        raw_source = str(row.get("source") or "")
        row["source_raw"] = raw_source
        row["source"] = SOURCE_LABELS.get(raw_source, raw_source)
    tags = store.cover_tags(row.get("album_id", "") for row in rows)
    for row in rows:
        row["cover_tag"] = tags.get(row.get("album_id", ""), "0")
    return rows




def pool_preview(st) -> dict:
    """What the station's rules actually select, so the admin can see the result."""
    conn = store.conn()
    rows = rules.rows_for_station(conn, st)
    artists = {(r["album_artist"] or r["artist"] or "?") for r in rows}
    albums = {
        (r["album_artist"] or r["artist"] or "?") + " — " + (r["album"] or "?")
        for r in rows
    }
    return {
        "tracks": len(rows),
        "artists": len(artists),
        "albums": len(albums),
        "years": (min((r["year"] for r in rows if r["year"]), default=0),
                  max((r["year"] for r in rows if r["year"]), default=0)),
    }


def station_context(st) -> dict:
    """Everything the station body needs, in one place for page and swap."""
    now = now_playing(st)
    return {
        "station": st,
        "stations": store.stations(),
        "now": now,
        "labels": config.CODEC_LABEL,
        "history": history_of(st, 15, now),
        "pool": pool_size(st),
    }


def stream_states(st, states: dict) -> list[dict]:
    """One row per stream the station publishes, for the page and the API alike."""
    return [
        {
            "codec": codec,
            "label": config.CODEC_LABEL[codec],
            "mount": st.mount_for(codec),
            "listeners": states[st.mount_for(codec)].listeners if st.mount_for(codec) in states else 0,
            "live": st.mount_for(codec) in states,
        }
        for codec in st.stream_set
    ]


def pool_size(st) -> int:
    try:
        return sum(1 for line in st.pool_file.read_text(encoding="utf-8").splitlines() if line.strip())
    except FileNotFoundError:
        return 0


def coverage_context(conn) -> dict:
    """Genre, feature and embedding coverage in one payload for both surfaces."""
    out = jobs.coverage(conn)
    extra = features.coverage_for(conn)
    if extra is not None:
        out["analysis"] = extra
    return out


def write_stations(items: list[dict]) -> None:
    atomic_write(
        config.CONFIG_DIR / "stations.json",
        json.dumps({"stations": items}, indent=2, ensure_ascii=False) + "\n",
    )


def _raw_stations() -> list[dict]:
    path = config.CONFIG_DIR / "stations.json"
    try:
        return json.loads(path.read_text(encoding="utf-8")).get("stations", [])
    except (OSError, ValueError):
        return []


def _slug(text: str) -> str:
    """A station id: lowercase letters, digits and single dashes."""
    cleaned = re.sub(r"[^a-z0-9]+", "-", (text or "").strip().lower()).strip("-")
    return cleaned[:32]


def _move_state(old: str, new: str) -> list[str]:
    """Carry a station's own files when its id changes: pool, history, queue."""
    moved = []
    for folder, suffix in (
        ("pools", ".m3u"),
        ("history", ".jsonl"),
        ("history", ".picks.jsonl"),
        ("queue", ".txt"),
    ):
        src = config.STATE_DIR / folder / f"{old}{suffix}"
        dst = config.STATE_DIR / folder / f"{new}{suffix}"
        if src.exists() and not dst.exists():
            src.rename(dst)
            moved.append(f"{folder}/{new}{suffix}")
    return moved


def _apply_station_script() -> str:
    """Regenerate spica.liq and ask the mixer to come back with it."""
    password = os.environ.get("ICECAST_SOURCE_PASSWORD", "")
    liqgen.write(store.reload_stations(), password)
    return _restart_mixer()


def _int_or_none(value: str) -> int | None:
    value = (value or "").strip()
    return int(value) if value.lstrip("-").isdigit() else None


def _restart_mixer() -> str:
    """Ask Liquidsoap to close; docker restarts it with the regenerated script."""
    try:
        mixer.close()
        return "The mixer was told to restart; every station returns in a few seconds."
    except Exception as exc:
        return f"mixer restart failed: {exc}"


def known_labels(names: list[str]) -> list[str]:
    """Only labels the library actually has; a typo would otherwise select nothing.

    The console offers the operator's collapsed vocabulary ("Electronic"), while the
    index stores the library's fine labels ("Nu Disco"), so a name counts as known when
    any stored label canonicalises to it — otherwise saving a station quietly drops the
    genre whose tracks are only stored fine.
    """
    conn = store.conn()
    canonical_labels = {
        genre_lib.fold(genre_lib.canonical(label))
        for label in label_queries.known(conn)
    }
    seen, out = set(), []
    for name in names:
        name = str(name or "").strip()
        if not name:
            continue
        # The console offers collapsed names ("Electronic"), the index stores the fine
        # ones ("Nu Disco"). A name the operator can pick is one that resolves into the
        # rollup, not one that appears verbatim in a column.
        if genre_lib.fold(genre_lib.canonical(name)) in canonical_labels and name not in seen:
            seen.add(name)
            out.append(name)
    return out

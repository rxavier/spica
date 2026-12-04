"""Templates, the station page's data, and the small helpers every route shares."""

from __future__ import annotations

import json
import os
import re
from datetime import datetime
from pathlib import Path

from .. import config, features, jobs
from ..atomic import atomic_write
from .. import genres as genre_lib
from .. import liqgen
from .. import icecast
from .. import ledger
from .. import mixer
from .. import navidrome
from .. import queue
from .. import store
from ..queries import labels as label_queries
from ..queries import tracks as track_queries
from fastapi import HTTPException
from fastapi.staticfiles import StaticFiles
from fastapi.templating import Jinja2Templates

PACKAGE = Path(__file__).resolve().parent.parent


static = StaticFiles(directory=PACKAGE / "static")


COVER_SIZE = 600  # the hero shows it up to 320px on a phone; 600 survives retina


THUMB_SIZE = 96  # the ledger and the request slips render at 38px; 96 survives retina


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


def next_up(st) -> str:
    """The next track by name, read from the mixer rather than the slot file.

    The slot file exists only between the picker writing it and the mixer taking it
    a second later, so it is not a stable answer. What Liquidsoap is holding is the
    real answer and it holds it for the length of the track on air. The slot label
    stays as the fallback for a mixer that cannot be reached.
    """
    try:
        waiting = mixer.queued_ids(st)
    except Exception:
        waiting = []
    if waiting:
        row = track_queries.track_by_id(store.conn(), waiting[0], "artist, title")
        if row:
            return f"{row['artist']} — {row['title']}"
    return queue.queued(st)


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
    # A station's title should be "Artist - Title". A URI here means the mixer
    # announced the request rather than the track, and printing it would put a wall
    # of credentials under the cover.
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
    return {
        "listeners": state.listeners if state else 0,
        "title": raw,
        "artist": artist,
        "song": song,
        "album": album,
        "queued": next_up(st),
        "why": entry.get("why", ""),
        "source": source,
        "source_label": SOURCE_LABELS.get(source, source),
        "track_id": track_id,
        "album_id": album_id,
        "cover_tag": store.cover_tag(album_id),
    }


SOURCE_LABELS = {
    "dj": "Pick",
    "llm": "Pick",                 # entries written before the rename
    "fallback_rotation": "Rotation",
    "standby": "Rotation",         # entries written before the rename
    "pool": "Rotation",
    "manual": "Manual",
}


def _local_tz():
    """The clock the ledger speaks in when the browser cannot answer."""
    from zoneinfo import ZoneInfo

    return ZoneInfo(os.environ.get("SPICA_TZ", "America/Montevideo"))


LOCAL_TZ = _local_tz()


def history_of(st, limit: int = 25, now: dict | None = None) -> list[dict]:
    """Most recent first, with the cover and a flag on the track that is playing."""
    live = store.norm(f"{now.get('artist', '')} {now.get('song', '')}") if now else ""
    rows = list(reversed(queue.recent(st, limit)))
    for row in rows:
        # the ledger prints a time in the margin, and the browser corrects it to
        # the listener's own clock; the server value is the fallback, in the
        # station's timezone rather than UTC.
        stamp = row.get("t") or ""
        row["stamp"] = stamp
        moment = ledger.parse_stamp(stamp)
        row["clock"] = (
            datetime.fromtimestamp(moment, tz=LOCAL_TZ).strftime("%H:%M")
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


def history_blocks(rows: list[dict]) -> list[dict]:
    """Every airing is one row; the picker no longer plays in sets."""
    return [{"kind": "track", "row": row} for row in rows]


templates.env.globals["history_blocks"] = history_blocks


def pool_preview(st) -> dict:
    """What the station's rules actually select, so the admin can see the result."""
    conn = store.conn()
    rows = navidrome.rows_for_station(conn, st)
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

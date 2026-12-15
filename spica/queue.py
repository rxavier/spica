"""Per-station queue and history on disk.

The mixer reads queue/<id>.txt on its short poll timer, pushes it into a Liquidsoap
request.queue and removes the file. One file is one slot: the first writer wins and a
second push is refused rather than overwriting a track the mixer has not taken yet.

Picks and the fallback rotation both write the same slot; a track is in exactly one
place, and the file disappearing means the mixer has it.
"""

from __future__ import annotations

import json
import threading
import time
from pathlib import Path

from . import config, subsonic
from .atomic import atomic_write
from .ledger import parse_stamp, picks_path, read_tail, utc_stamp


def _write(station: config.Station, uri: str, label: str) -> None:
    """Fill the slot. The label is written first, so the queue file existing means
    its label exists too — the other order left a waiting track with no name after a
    crash, and the page reported nothing queued."""
    atomic_write(station.queue_file.with_suffix(".label"), (label or "").strip() + "\n")
    atomic_write(station.queue_file, uri + "\n")


def push(station: config.Station, uri: str, label: str = "") -> bool:
    """Hand the mixer the next track. False when one is already waiting.

    First writer wins, because the mixer takes the file on its next tick and
    whatever it takes is what airs: a second push must not overwrite an unconsumed
    one and silently drop a track. This is how the pick loop feeds the station — a
    background pick may wait, but it never preempts.
    """
    if station.queue_file.exists():
        return False
    _write(station, uri, label)
    return True


def replace(station: config.Station, uri: str, label: str = "") -> str:
    """Take the slot whether or not it is free. Returns the track id it displaced.

    For the two things a person asked for — a listener request and an operator's
    forced pick. They are instructions, not suggestions, so they go next; the caller
    puts the displaced id back at the head of the pool, since a track that never
    aired should not be a full rotation away from playing.
    """
    displaced = ""
    if station.queue_file.exists():
        try:
            displaced = subsonic.song_id(station.queue_file.read_text(encoding="utf-8"))
        except OSError:
            displaced = ""
    _write(station, uri, label)
    return displaced


def clear(station: config.Station) -> None:
    """Drop an unconsumed queue slot, e.g. when a station goes off air.

    Overwrite with an empty slot instead of unlinking it: the Liquidsoap poll checks
    for existence and then reads the file, so an unlink in between would raise inside
    its polling thread and stop it until the mixer restarts.
    """
    if not station.queue_file.exists():
        return
    try:
        atomic_write(station.queue_file, "")
    except OSError:
        pass
    try:
        station.queue_file.with_suffix(".label").unlink()
    except OSError:
        pass


def queued(station: config.Station) -> str:
    """The track waiting for the mixer, by name — empty once it has been taken.

    The file disappearing is what says the mixer has it; until then the label beside
    it is the only thing worth putting in front of a listener.
    """
    if not station.queue_file.exists():
        return ""
    try:
        return station.queue_file.with_suffix(".label").read_text(encoding="utf-8").strip()
    except FileNotFoundError:
        return ""


# The ledgers are append-only; these are the tails worth keeping. The picker needs
# the last few dozen picks, the pages need recent history, and nothing needs every
# airing since install. A file is rewritten only when it outgrows the byte cap, so
# the common path is one append. At the observed pace, 10k plays is about a month
# and 2.5k picks is about a week. The pick cap must stay above the worst-case tail
# (a pick line with 64 top entries runs to ~7.5 KB, so 2.5k lines is ~19 MB).
PLAYS_KEPT = 10_000
PLAYS_MAX_BYTES = 3_500_000
PICKS_KEPT = 2_500
PICKS_MAX_BYTES = 25_000_000


def _trim(path: Path, keep: int, max_bytes: int) -> None:
    """Keep the newest ``keep`` lines once the file outgrows ``max_bytes``."""
    try:
        if path.stat().st_size <= max_bytes:
            return
        lines = read_tail(path, keep)
        atomic_write(path, "".join(line + "\n" for line in lines))
    except OSError:
        pass


_history_lock = threading.Lock()
_picks_lock = threading.Lock()


def record(station: config.Station, track_id: str, title: str, artist: str, source: str, why: str = "") -> None:
    station.history_file.parent.mkdir(parents=True, exist_ok=True)
    entry = {
        "t": utc_stamp(),
        "id": track_id,
        "title": title,
        "artist": artist,
        "source": source,
        "why": why,
    }
    with _history_lock:
        with station.history_file.open("a", encoding="utf-8") as fh:
            fh.write(json.dumps(entry, ensure_ascii=False) + "\n")
        _trim(station.history_file, PLAYS_KEPT, PLAYS_MAX_BYTES)


def split_title(raw: str) -> tuple[str, str]:
    """Icecast reports one string, "Artist - Song"; the pages want them apart."""
    raw = (raw or "").strip()
    if " - " in raw:
        artist, song = raw.split(" - ", 1)
        return artist.strip(), song.strip()
    return "", raw


def record_pick(station: config.Station, track_id: str, title: str, artist: str,
                reason: str = "", presence: str = "", detail: dict | None = None) -> None:
    """What the picker chose. Kept apart from history, which only records plays.

    The presence reading is logged with it: "why was the picker running at 3 a.m.?" is
    a question that comes back. `detail` carries the picker's strategy and coverage,
    so the admin can see whether the ranker or the fallback chose it.
    """
    station.history_file.parent.mkdir(parents=True, exist_ok=True)
    entry: dict[str, object] = {
        "t": utc_stamp(), "id": track_id,
        "title": title, "artist": artist, "reason": reason, "presence": presence,
    }
    if detail:
        if detail.get("strategy"):
            entry["strategy"] = str(detail["strategy"])[:24]
        if detail.get("coverage") is not None:
            entry["coverage"] = detail["coverage"]
        if detail.get("score") is not None:
            entry["score"] = detail["score"]
        if detail.get("post") is not None:
            entry["post"] = detail["post"]
        if detail.get("ceiling") is not None:
            entry["ceiling"] = detail["ceiling"]
        if detail.get("year") is not None:
            entry["year"] = detail["year"]
        if detail.get("penalty_detail"):
            entry["penalty_detail"] = {
                str(name): round(float(value), 3)
                for name, value in detail["penalty_detail"].items()
            }
        if detail.get("year_escape"):
            entry["year_escape"] = True
        if detail.get("artist_rank") is not None:
            entry["artist_rank"] = int(detail["artist_rank"])
        if detail.get("candidates") is not None:
            entry["candidates"] = detail["candidates"]
        if detail.get("penalties"):
            entry["penalties"] = list(detail["penalties"])[:12]
        if detail.get("top"):
            entry["top"] = list(detail["top"])[:64]
    path = picks_path(station)
    with _picks_lock:
        with path.open("a", encoding="utf-8") as fh:
            fh.write(json.dumps(entry, ensure_ascii=False) + "\n")
        _trim(path, PICKS_KEPT, PICKS_MAX_BYTES)


# A restart re-announces the track that is already playing, usually seconds later.
# Two plays of the same track further apart than this are two plays: a station that
# resumes hours later picks up exactly where it stopped.
DUPE_ANNOUNCE_S = 120


def recent(station: config.Station, n: int = 20) -> list[dict]:
    """The last n plays, newest last, with a restart's re-announce collapsed.

    Only the tail of the file is read, and the window grows until n real plays come
    back, so de-duplication never returns fewer than asked for.
    """
    want = max(1, n)
    grab = want + 4
    while True:
        out: list[dict] = []
        lines = read_tail(station.history_file, grab)
        for line in lines:
            try:
                entry = json.loads(line)
            except json.JSONDecodeError:
                continue
            if out and (out[-1].get("artist"), out[-1].get("title")) == (
                entry.get("artist"), entry.get("title")
            ):
                first, second = parse_stamp(out[-1].get("t")), parse_stamp(entry.get("t"))
                if first is None or second is None or second - first <= DUPE_ANNOUNCE_S:
                    continue  # the same announce twice, not a second play
            out.append(entry)
        if len(out) >= want or len(lines) < grab:
            return out[-want:]
        grab *= 2


def recent_ids(station: config.Station, n: int = 40) -> set[str]:
    return {e["id"] for e in recent(station, n) if e.get("id")}

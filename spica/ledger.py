"""The append-only ledgers: what played, and what the picker chose.

Both are JSONL files under the station's history directory. They only grow, so every
reader here walks back from the end instead of parsing the whole file. The repeat
windows live with the picker's guards, not here.
"""

from __future__ import annotations

import json
import time
from datetime import datetime
from pathlib import Path

from . import config

STAMP_FORMAT = "%Y-%m-%dT%H:%M:%SZ"


def utc_stamp(when: float | None = None) -> str:
    """A ledger timestamp: UTC, second precision, one spelling everywhere."""
    return time.strftime(STAMP_FORMAT, time.gmtime(when))


def parse_stamp(raw) -> float | None:
    """A ledger timestamp to epoch seconds, or None when it is unusable."""
    text = str(raw or "").strip()
    if not text:
        return None
    try:
        return datetime.fromisoformat(text.replace("Z", "+00:00")).timestamp()
    except ValueError:
        return None


def picks_path(station: config.Station) -> Path:
    return station.history_file.with_suffix(".picks.jsonl")


def read_tail(path: Path, count: int, block: int = 65536) -> list[str]:
    """The last `count` non-empty lines of a file, without reading the rest.

    These files are append-only and never trimmed, so "the last fifteen plays" used
    to mean parsing every line the station had ever aired — twice a minute, forever.
    Reading backwards from the end costs the same at two hundred lines or two
    million. A window that starts mid-line drops that line rather than decoding
    half a character.
    """
    try:
        with path.open("rb") as fh:
            fh.seek(0, 2)
            pos = fh.tell()
            buf = b""
            while pos > 0 and buf.count(b"\n") <= count:
                step = min(block, pos)
                pos -= step
                fh.seek(pos)
                buf = fh.read(step) + buf
    except FileNotFoundError:
        return []
    lines = buf.split(b"\n")
    if pos > 0 and lines:
        lines = lines[1:]  # the first one was cut by the window
    if lines and not buf.endswith(b"\n"):
        lines = lines[:-1]  # a record still being written
    out = [line.decode("utf-8", "replace") for line in lines if line.strip()]
    return out[-count:] if count else out


def read_records(path: Path, count: int) -> list[dict]:
    """The last `count` JSON records, skipping a half-written or corrupt line."""
    out: list[dict] = []
    for line in read_tail(path, count):
        try:
            out.append(json.loads(line))
        except json.JSONDecodeError:
            continue
    return out


def recent_picks(station: config.Station, n: int = 12) -> list[dict]:
    """The last n picks, oldest first."""
    return read_records(picks_path(station), n)


def pick_for(station: config.Station, track_id: str = "", title: str = "",
             within: float = 30 * 60) -> dict:
    """The most recent pick for this track or title, if it was chosen recently."""
    from .store import norm

    key = norm(title)
    cutoff = time.time() - within
    for entry in reversed(recent_picks(station, 40)):
        at = parse_stamp(entry.get("t"))
        if at is None:
            continue
        if at < cutoff:
            break
        # The id is the identity. A title match is only for a track the index
        # could not resolve; otherwise a rotation airing that shares a title with
        # a recent pick would be attributed to the picker.
        if track_id:
            matched = str(entry.get("id") or "") == track_id
        else:
            matched = bool(key) and norm(entry.get("title")) == key
        if matched:
            return entry
    return {}


def reason_for(station: config.Station, track_id: str = "", title: str = "") -> str:
    """The reason the picker gave for this track, if it picked it recently."""
    return str(pick_for(station, track_id=track_id, title=title).get("reason") or "")

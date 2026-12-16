"""Liquidsoap's control server, used for two things: asking how much is already
queued, and closing the process so docker restarts it with a new script."""

from __future__ import annotations

import os
import re
import socket
import threading
import time

from . import config, subsonic
from .atomic import atomic_write

# One long-lived telnet connection instead of one per command. The picker asks the
# mixer for its queue every 20 s per station; a fresh connection each time made
# Liquidsoap log "New client / disconnected without saying goodbye" all day, and
# left the control server logging a connection per request. Commands are serialized
# on the shared session; a dropped connection is reopened once.
_session: socket.socket | None = None
_session_addr: tuple[str, int] | None = None
_session_lock = threading.Lock()


def _drop_session() -> None:
    global _session, _session_addr
    sock, _session, _session_addr = _session, None, None
    if sock is not None:
        try:
            sock.close()
        except OSError:
            pass


def _exchange(sock: socket.socket, line: str, timeout: float) -> str:
    sock.settimeout(timeout)
    sock.sendall(line.encode() + b"\n")
    buf = b""
    while b"END\r\n" not in buf:
        try:
            chunk = sock.recv(4096)
        except socket.timeout as exc:
            raise ConnectionError("timed out waiting for mixer") from exc
        if not chunk:
            raise ConnectionError("mixer closed the control connection")
        buf += chunk
    return buf.decode(errors="replace").replace("END\r\n", "").replace("\r", "").strip()


def command(line: str, timeout: float = 3.0) -> str:
    """Send one command and return its reply without the END sentinel."""
    global _session, _session_addr
    host, _, port = config.LIQ_TELNET.rpartition(":")
    addr = (host, int(port))
    with _session_lock:
        for attempt in (0, 1):
            reused = _session is not None and _session_addr == addr
            try:
                if not reused:
                    _drop_session()
                    _session = socket.create_connection(addr, timeout=timeout)
                    _session_addr = addr
                return _exchange(_session, line, timeout)
            except OSError:
                _drop_session()
                if not reused or attempt == 1:
                    raise
        raise AssertionError("unreachable")


def _switches(station, codec, verb: str) -> bool:
    codecs = (codec,) if codec is not None else station.stream_set
    ok = True
    for one in codecs:
        try:
            reply = command(f"out_{station.id}_{one}.{verb}")
        except OSError:
            return False
        ok = ok and not reply.startswith("ERROR")
    return ok


def start(station, codec=None) -> bool:
    """Open one stream's Icecast source, or all of them.

    Each stream is a separate encoder, so opening only the one somebody asked for
    is the difference between one core-percent and three.
    """
    return _switches(station, codec, "start")


def stop(station, codec=None) -> bool:
    """Close a stream: its mount disappears and its encoder stops burning CPU."""
    return _switches(station, codec, "stop")


def start_stage(station) -> bool:
    """Start the silent staging clock used to settle a synthetic handoff."""
    try:
        reply = command(f"stage_{station.id}.start")
    except OSError:
        return False
    return not reply.startswith("ERROR")


def stop_stage(station) -> bool:
    """Stop the staging clock after it has switched the source to the cue-in track."""
    try:
        reply = command(f"stage_{station.id}.stop")
    except OSError:
        return False
    return not reply.startswith("ERROR")


def live_line(station) -> str:
    """The line the station source most recently stamped."""
    try:
        return command(f"live_line_{station.id}").strip()
    except OSError:
        return ""


def all_rids() -> set[int] | None:
    """Every request id Liquidsoap currently knows, or None on control failure."""
    try:
        reply = command("request.all")
    except OSError:
        return None
    return {int(token) for token in reply.split() if token.isdigit()}


def wait_new_request(before: set[int] | None, uri: str,
                     timeout: float = 4.0) -> int | None:
    """Wait for *this* freshly queued request to resolve; return its id.

    Request ids are global across all stations in the shared mixer process, so a
    new numeric id alone is not enough: match the request's initial URI too.
    """
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            rids = command("request.all")
        except OSError:
            return None
        for token in rids.split():
            if not token.isdigit():
                continue
            rid = int(token)
            if before is not None and rid in before:
                continue
            try:
                meta = command(f"request.metadata {rid}")
            except OSError:
                return None
            if _initial_uri(meta) != uri:
                continue
            if 'status="ready"' in meta:
                return rid
            if 'status="failed"' in meta:
                return None
        time.sleep(0.05)
    return None


def pending_rids(station) -> list[str] | None:
    """Request ids still waiting in the station's queue; None on control failure."""
    return _pending_rids(station)


def clear_waiting(station) -> bool:
    """Remove every waiting request from the station's queue, keeping the current one."""
    rids = _pending_rids(station)
    if rids is None:
        return False
    for rid in rids:
        try:
            reply = command(f"q_{station.id}.remove {rid}")
        except OSError:
            return False
        if reply.startswith("ERROR"):
            return False
    return True


def skip(station, codec: str | None = None) -> bool:
    """Skip the station's current (possibly paused) track to the next request.

    Used while the staging clock is running in a synthetic->live handoff. Skipping
    through the stopped Icecast output is deferred until that output starts, which
    lets the old track leak into the encoder; the active staging output executes
    the skip immediately and the handoff waits for the source line to change.
    """
    try:
        reply = command(f"stage_{station.id}.skip")
    except OSError:
        return False
    return not reply.startswith("ERROR")


def _pending_rids(station) -> list[str] | None:
    """Request ids the station's queue holds, in order. None if it did not answer."""
    try:
        reply = command(f"q_{station.id}.queue")
    except OSError:
        return None
    if reply.startswith("ERROR"):
        return None
    return [rid for rid in reply.split() if rid.isdigit()]


def _initial_uri(metadata: str) -> str:
    """The request's original URI, with Liquidsoap's escaping undone.

    The gain annotation puts a quoted value inside the URI, and the metadata line
    escapes it (`initial_uri="annotate:liq_amplify=\\"-10.9 dB\\":http://…"`).
    Splitting on the first quote cuts the URI in half, which made every queued track
    look like it had no library id.
    """
    match = re.search(r'initial_uri="((?:\\.|[^"\\])*)"', metadata)
    if not match:
        return ""
    return re.sub(r"\\(.)", r"\1", match.group(1))


def pending_uris(station) -> list[str] | None:
    """The URIs waiting in the station's queue, in the order they will play.

    None means the control server did not answer, which is not the same as an empty
    queue: one means "nothing is waiting", the other means "I cannot tell".
    """
    rids = _pending_rids(station)
    if rids is None:
        return None
    out = []
    for rid in rids:
        try:
            meta = command(f"request.metadata {rid}")
        except OSError:
            return None
        uri = _initial_uri(meta)
        if uri:
            out.append(uri)
    return out


def queued_ids(station) -> list[str]:
    """Library ids of the requests waiting, in the order they will play."""
    return [song for song in (subsonic.song_id(uri) for uri in pending_uris(station) or []) if song]


_NOW_OFFSET: dict[str, int] = {}
_now_lock = threading.Lock()


def _offset_file(station):
    return station.now_file.with_suffix(".offset")


def _load_offset(station, size: int) -> int:
    """Where the previous process stopped. A fresh start begins at the end of the file.

    The offset has to outlive the process: the picker restarts, and replaying the
    file from zero would re-record everything the station played while the picker
    was down as fresh plays — and crowd the picker's avoid list with them. Seeding a
    first run to the current size loses nothing worth having; a couple of tracks
    from before the cursor existed are not evidence about now.
    """
    try:
        saved = int(_offset_file(station).read_text(encoding="utf-8").strip() or 0)
    except (OSError, ValueError):
        return size
    if saved < 0 or saved > size:  # the file went backwards under us
        # Skip what is there rather than replaying it: those lines may already be
        # in the ledger, and a second pass would add them again.
        return size
    return saved


def _save_offset(station, offset: int) -> None:
    try:
        atomic_write(_offset_file(station), f"{offset}\n")
    except OSError:
        pass


def now_tail(station) -> str:
    """The last track the mixer stamped, without consuming it."""
    with _now_lock:
        return _now_tail(station)


def _now_tail(station) -> str:
    """The unlocked reader behind `now_tail`.

    Icecast carries a title only on the MP3 mount; Ogg streams (Opus, FLAC) carry
    their metadata inside the stream. The mixer writes this file the moment a track
    starts, so reading it is the freshest answer that works for every codec.
    """
    path = station.now_file
    try:
        with path.open("rb") as fh:
            fh.seek(0, 2)
            start = max(0, fh.tell() - 4096)
            fh.seek(start)
            chunk = fh.read()
    except OSError:
        return ""
    lines = chunk.split(b"\n")
    if start > 0 and lines:
        lines = lines[1:]  # the window cut the first line, so it is not a whole one
    if lines and not chunk.endswith(b"\n"):
        lines = lines[:-1]  # the last line is still being written
    for line in reversed(lines):
        text = line.decode("utf-8", "replace").strip()
        if text:
            return text
    return ""


def write_now(station, line: str) -> list[str]:
    """Append a synthetic track start and advance the reader past it.

    Any live lines still waiting before this point are returned rather than skipped;
    the caller records them first. `now_lines` owns the offset into the file, and
    moving it past the new line keeps the app loop from recording the synthetic
    start a second time.
    """
    line = (line or "").strip()
    if not line:
        return []
    path = station.now_file
    path.parent.mkdir(parents=True, exist_ok=True)
    with _now_lock:
        pending = _now_lines(station)
        with path.open("ab") as fh:
            fh.write(line.encode("utf-8") + b"\n")
        _NOW_OFFSET[station.id] = path.stat().st_size
        _save_offset(station, _NOW_OFFSET[station.id])
        return pending


def now_lines(station) -> list[str]:
    """Tracks the mixer has started since the last call, oldest first."""
    with _now_lock:
        return _now_lines(station)


def _now_lines(station) -> list[str]:
    """The unlocked reader behind `now_lines`.

    The ledger cannot come from Icecast once the clock outlives the mount: a closed
    mount has no title. The mixer appends "artist - title" to a file as each track
    starts, and this reads whatever is new.

    Everything here is byte-oriented. The lines carry accents ("Los Wálters"), and
    splitting decoded text then re-encoding it to recover an offset drifts as soon as
    a chunk boundary lands inside a character.
    """
    path = station.now_file
    try:
        size = path.stat().st_size
    except OSError:
        return []

    offset = _NOW_OFFSET.get(station.id)
    if offset is None:
        offset = _load_offset(station, size)
        _NOW_OFFSET[station.id] = offset
        if not _offset_file(station).exists():
            _save_offset(station, offset)  # remember the decision across restarts
    if offset > size:  # truncated or rewritten under us
        offset = 0
        _NOW_OFFSET[station.id] = offset

    out: list[str] = []
    if size > offset:
        try:
            with path.open("rb") as fh:
                fh.seek(offset)
                chunk = fh.read(size - offset)
        except OSError:
            return []
        cut = chunk.rfind(b"\n")
        if cut >= 0:  # anything after the last newline is still being written
            for raw in chunk[:cut].split(b"\n"):
                line = raw.decode("utf-8", "replace").strip()
                if line:
                    out.append(line)
            offset += cut + 1
            _NOW_OFFSET[station.id] = offset
            _save_offset(station, offset)

    # Rotate only once everything has been consumed, so a full file cannot hide
    # unread plays. Keep the current line and its mtime: now_tail and now_timing
    # read both for the track that is on air, including synthetic stations that
    # keep offset == size.
    if size > 512_000 and offset >= size:
        try:
            tail = _now_tail(station)
            kept = (tail + "\n").encode("utf-8") if tail else b""
            stat = path.stat()
            path.write_bytes(kept)
            os.utime(path, (stat.st_atime, stat.st_mtime))
            _NOW_OFFSET[station.id] = len(kept)
            _save_offset(station, len(kept))
        except OSError:
            pass
    return out


def close() -> None:
    """Ask Liquidsoap to exit; docker's restart policy brings it back."""
    try:
        command("shutdown")
    except OSError:
        pass
    with _session_lock:
        _drop_session()

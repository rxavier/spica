"""The pick loop's degraded path: no control connection, still pick.

Telnet down used to read as "the queue has nothing" and then iterate the None.
The cooldown exists so picking continues while the mixer is unreachable — the
queue is a file — and this pins that the loop reaches the picker instead of
erroring every poll.
"""

from __future__ import annotations

import asyncio
import contextlib
import threading
from dataclasses import replace

from spica import app as application


def test_the_loop_picks_when_the_control_server_is_down(
    monkeypatch, station, tmp_path,
):
    calls: list[list[str]] = []
    picked = threading.Event()

    def fake_pick(lib, st, *, queued=None):
        calls.append(queued)
        picked.set()
        return None

    monkeypatch.setattr(application.store, "db_path", lambda: tmp_path / "index.db")
    monkeypatch.setattr(application.store, "stations", lambda: [station])
    monkeypatch.setattr(application.store, "library", lambda: object())
    monkeypatch.setattr(application.icecast, "listen_states", lambda: {})
    monkeypatch.setattr(application.mixer, "now_lines", lambda st: [])
    monkeypatch.setattr(application.icecast, "live_mount",
                        lambda states, st: ("test-mp3", object()))
    monkeypatch.setattr(application.icecast, "total_listeners",
                        lambda states, st: 1)
    monkeypatch.setattr(application.presence, "report",
                        lambda station_id, listeners: {"listening": True,
                                                       "reason": "test"})
    monkeypatch.setattr(application.queue, "queued", lambda st: "")
    monkeypatch.setattr(application.mixer, "pending_uris", lambda st: None)
    monkeypatch.setattr(application.config, "PICK_COOLDOWN", 0)
    monkeypatch.setattr(application.config, "POLL_S", 0)
    monkeypatch.setattr(application.picker, "pick_next", fake_pick)
    monkeypatch.setattr(application, "LAST", {})

    async def drive() -> None:
        task = asyncio.create_task(application.loop())
        try:
            assert await asyncio.to_thread(picked.wait, 2.0), "the loop never picked"
        finally:
            task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await task

    asyncio.run(drive())
    assert calls == [[]], "no queue reply means an empty queued list, not an error"


def test_the_loop_programs_with_no_listeners_and_no_live_mount(
    monkeypatch, station, tmp_path,
):
    """Nobody listening must not stop the picker: the dummy sink keeps the clock."""
    calls: list[list[str]] = []
    picked = threading.Event()

    def fake_pick(lib, st, *, queued=None):
        calls.append(queued)
        picked.set()
        return None

    monkeypatch.setattr(application.store, "db_path", lambda: tmp_path / "index.db")
    monkeypatch.setattr(application.store, "stations", lambda: [station])
    monkeypatch.setattr(application.store, "library", lambda: object())
    monkeypatch.setattr(application.icecast, "listen_states", lambda: {})
    monkeypatch.setattr(application.mixer, "now_lines", lambda st: [])
    monkeypatch.setattr(application.icecast, "live_mount",
                        lambda states, st: None)
    monkeypatch.setattr(application.icecast, "total_listeners",
                        lambda states, st: 0)
    monkeypatch.setattr(application.presence, "report",
                        lambda station_id, listeners: {"listening": False,
                                                       "reason": "idle"})
    monkeypatch.setattr(application.queue, "queued", lambda st: "")
    monkeypatch.setattr(application.mixer, "pending_uris", lambda st: None)
    monkeypatch.setattr(application.config, "PICK_COOLDOWN", 0)
    monkeypatch.setattr(application.config, "POLL_S", 0)
    monkeypatch.setattr(application.picker, "pick_next", fake_pick)
    monkeypatch.setattr(application, "LAST", {})

    async def drive() -> None:
        task = asyncio.create_task(application.loop())
        try:
            assert await asyncio.to_thread(picked.wait, 2.0), "the loop never picked"
        finally:
            task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await task

    asyncio.run(drive())
    assert calls == [[]]


def test_a_gated_station_waits_for_a_listener(monkeypatch, station, tmp_path):
    """always_pick=False brings back the live-mount and presence gates."""
    gated = replace(station, always_pick=False)
    calls: list[list[str]] = []
    picked = threading.Event()

    def fake_pick(lib, st, *, queued=None):
        calls.append(queued)
        picked.set()
        return None

    monkeypatch.setattr(application.store, "db_path", lambda: tmp_path / "index.db")
    monkeypatch.setattr(application.store, "stations", lambda: [gated])
    monkeypatch.setattr(application.store, "library", lambda: object())
    monkeypatch.setattr(application.icecast, "listen_states", lambda: {})
    monkeypatch.setattr(application.mixer, "now_lines", lambda st: [])
    monkeypatch.setattr(application.icecast, "live_mount",
                        lambda states, st: None)
    monkeypatch.setattr(application.icecast, "total_listeners",
                        lambda states, st: 0)
    monkeypatch.setattr(application.presence, "report",
                        lambda station_id, listeners: {"listening": False,
                                                       "reason": "idle"})
    monkeypatch.setattr(application.queue, "queued", lambda st: "")
    monkeypatch.setattr(application.mixer, "pending_uris", lambda st: None)
    monkeypatch.setattr(application.config, "PICK_COOLDOWN", 0)
    monkeypatch.setattr(application.config, "POLL_S", 0)
    monkeypatch.setattr(application.picker, "pick_next", fake_pick)
    monkeypatch.setattr(application, "LAST", {})

    async def drive() -> None:
        task = asyncio.create_task(application.loop())
        try:
            assert not await asyncio.to_thread(picked.wait, 0.3), (
                "a gated station picked with nobody listening")
        finally:
            task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await task

    asyncio.run(drive())
    assert calls == []

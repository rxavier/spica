"""The pick loop: when it programs, when it waits, and its degraded control path.

The loop is driven through `application.loop()` with every external call stubbed. The
cases pin the always_pick gate (off-air and idle versus a listener) and that a broken
telnet control connection still reaches the picker.
"""

from __future__ import annotations

import asyncio
import contextlib
import threading
import time
from dataclasses import replace

from spica import app as application


def _run_loop(monkeypatch, station, tmp_path, *, mount, listeners, listening,
              wait: float = 2.0):
    """Drive the loop for a moment; return (picked, calls, LAST)."""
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
                        lambda states, st: mount)
    monkeypatch.setattr(application.icecast, "total_listeners",
                        lambda states, st: listeners)
    if not station.always_pick:
        monkeypatch.setattr(application.presence, "report",
                            lambda station_id, listeners: {
                                "listening": listening, "reason": "test"})
    monkeypatch.setattr(application.queue, "queued", lambda st: "")
    monkeypatch.setattr(application.mixer, "pending_uris", lambda st: None)
    monkeypatch.setattr(application.config, "PICK_COOLDOWN", 0)
    monkeypatch.setattr(application.config, "POLL_S", 0)
    monkeypatch.setattr(application.picker, "pick_next", fake_pick)
    monkeypatch.setattr(application, "LAST", {})

    async def drive() -> None:
        task = asyncio.create_task(application.loop())
        try:
            await asyncio.to_thread(picked.wait, wait)
        finally:
            task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await task

    asyncio.run(drive())
    return picked.is_set(), calls, application.LAST


def test_the_loop_picks_when_the_control_server_is_down(
    monkeypatch, station, tmp_path,
):
    picked, calls, _ = _run_loop(
        monkeypatch, station, tmp_path,
        mount=("test-mp3", object()), listeners=1, listening=True)
    assert picked, "the loop never picked"
    assert calls == [[]], "no queue reply means an empty queued list, not an error"


def test_the_loop_programs_with_no_listeners_and_no_live_mount(
    monkeypatch, station, tmp_path,
):
    """Nobody listening must not stop the picker: the synthetic clock covers off air."""
    picked, calls, _ = _run_loop(
        monkeypatch, station, tmp_path,
        mount=None, listeners=0, listening=False)
    assert picked, "the always_pick default must program for an empty room"
    assert calls == [[]]


def test_a_gated_station_waits_for_a_listener(monkeypatch, station, tmp_path):
    """always_pick=False brings back the live-mount and presence gates."""
    gated = replace(station, always_pick=False)
    picked, calls, last = _run_loop(
        monkeypatch, gated, tmp_path,
        mount=None, listeners=0, listening=False, wait=0.3)
    assert not picked, "a gated station picked with nobody listening"
    assert calls == []
    assert last[gated.id]["why"] == "off air — no mount"


def test_a_gated_station_picks_when_the_listener_arrives(
    monkeypatch, station, tmp_path,
):
    gated = replace(station, always_pick=False)
    picked, calls, _ = _run_loop(
        monkeypatch, gated, tmp_path,
        mount=("test-mp3", object()), listeners=1, listening=True)
    assert picked, "a gated station must pick once somebody can hear it"
    assert calls == [[]]


def test_the_stale_script_warning_ignores_the_staging_sink(monkeypatch, tmp_path):
    from spica import config

    script = tmp_path / "spica.liq"
    monkeypatch.delenv("SPICA_LIQ", raising=False)
    monkeypatch.setattr(config, "CONFIG_DIR", tmp_path)
    warnings: list[str] = []
    monkeypatch.setattr(application.log, "warning", lambda msg, *a: warnings.append(str(msg)))

    script.write_text('output.dummy(id="stage_alt", start=false, fallible=true, s_alt)\n',
                      encoding="utf-8")
    application._warn_stale_script()
    assert warnings == []

    script.write_text('output.dummy(id="clock_alt", fallible=true, s_alt)\n',
                      encoding="utf-8")
    application._warn_stale_script()
    assert len(warnings) == 1
    assert "clock_" in warnings[0]


def test_the_loop_leaves_a_synthetic_station_to_its_clock(
    monkeypatch, station, tmp_path,
):
    from spica import synthetic

    synthetic._states[station.id] = synthetic.State(
        mode="synth", track_id="t1", duration=120, started_at=time.time())
    picked, calls, last = _run_loop(
        monkeypatch, station, tmp_path,
        mount=None, listeners=0, listening=False, wait=0.3)
    assert not picked, "the loop must not also program off the synthetic clock"
    assert last[station.id]["why"] == "off air — synthetic clock"

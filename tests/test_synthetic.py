"""The off-air synthetic clock: advancing, recording and going live."""

from __future__ import annotations

import time
from types import SimpleNamespace

import pytest

from spica import config, mixer, navidrome, synthetic
from spica.picker.schemas import Pick


@pytest.fixture(autouse=True)
def _clean_clocks():
    synthetic.reset()
    yield
    synthetic.reset()


def _track(track_id: str = "t1", duration: int = 20) -> navidrome.Track:
    return navidrome.Track(
        id=track_id,
        uri=f'annotate:liq_amplify="-2.0 dB":http://navidrome/rest/stream?id={track_id}',
        title=f"Song {track_id}",
        artist="Artist",
        album="Album",
        album_id="album-1",
        track_no=1,
        year=2020,
        genre="Pop",
        duration=duration,
    )


def _prepare_dirs(st):
    for sub in ("now", "queue", "pools", "history"):
        (config.STATE_DIR / sub).mkdir(parents=True, exist_ok=True)


def test_tick_advances_by_duration_and_records_the_play(monkeypatch, station, tmp_path):
    _prepare_dirs(station)
    picks = [
        Pick(track=_track("t1", 20), reason="Ranker", strategy="topk"),
        Pick(track=_track("t2", 20), reason="Ranker", strategy="topk"),
    ]
    chosen = iter(picks)
    plays = []
    recorded_picks = []
    monkeypatch.setattr(synthetic, "_choose", lambda st: next(chosen))
    monkeypatch.setattr(synthetic.store, "stations", lambda: [station])
    monkeypatch.setattr(synthetic.store, "library", lambda: object())
    monkeypatch.setattr(synthetic.presence, "reason", lambda sid, listeners: "idle")
    monkeypatch.setattr(
        synthetic.queue, "record_pick",
        lambda st, tid, title, artist, reason="", presence="", detail=None:
            recorded_picks.append((tid, reason)),
    )
    monkeypatch.setattr(synthetic.pool, "skip_past", lambda stations, tid, log=print: None)
    monkeypatch.setattr(
        synthetic.plays, "record_track",
        lambda st, tid, title, artist: plays.append((tid, title)),
    )
    monkeypatch.setattr(mixer, "_NOW_OFFSET", {})

    clock = [1_000.0]
    monkeypatch.setattr(
        synthetic, "time",
        SimpleNamespace(time=lambda: clock[0], monotonic=time.monotonic,
                        sleep=time.sleep),
    )

    synthetic.enter(station)
    state = synthetic._states[station.id]
    assert state.mode == "synth"
    assert state.track_id == "t1"
    assert state.started_at == 1_000.0
    assert station.now_file.read_text(encoding="utf-8").splitlines() == ["Artist - Song t1"]
    assert plays == [("t1", "Song t1")]
    assert recorded_picks == [("t1", "Ranker")]

    clock[0] = 1_021.0
    synthetic.tick_all()

    assert state.track_id == "t2"
    assert state.started_at == 1_020.0
    assert station.now_file.read_text(encoding="utf-8").splitlines() == [
        "Artist - Song t1", "Artist - Song t2",
    ]
    assert plays == [("t1", "Song t1"), ("t2", "Song t2")]
    assert recorded_picks == [("t1", "Ranker"), ("t2", "Ranker")]


def test_go_live_cues_the_current_track_without_skipping_when_already_current(
    monkeypatch, station,
):
    _prepare_dirs(station)
    synthetic._states[station.id] = synthetic.State(
        mode="synth",
        track_id="t1",
        uri='annotate:liq_amplify="-2.0 dB":http://navidrome/rest/stream?id=t1',
        line="Artist - Song t1",
        started_at=1_000.0,
        duration=100,
    )
    monkeypatch.setattr(
        synthetic, "time",
        SimpleNamespace(time=lambda: 1_030.4, monotonic=time.monotonic,
                        sleep=time.sleep),
    )
    monkeypatch.setattr(mixer, "all_rids", lambda: {1})
    pushed = []
    monkeypatch.setattr(synthetic.queue, "push", lambda st, uri, line: pushed.append(uri) or True)
    monkeypatch.setattr(mixer, "wait_new_request", lambda before: 2)
    monkeypatch.setattr(mixer, "pending_rids", lambda st: [])
    skipped = []
    monkeypatch.setattr(mixer, "skip", lambda st, codec=None: skipped.append(codec) or True)
    started = []
    monkeypatch.setattr(mixer, "start", lambda st, codec=None: started.append(codec) or True)

    assert synthetic.go_live(station, "mp3") is True
    assert pushed == [
        'annotate:liq_cue_in=30.0,liq_amplify="-2.0 dB":'
        "http://navidrome/rest/stream?id=t1"
    ]
    assert skipped == []
    assert started == ["mp3"]
    assert synthetic._states[station.id].mode == "live"


def test_go_live_skips_a_paused_track_when_the_new_request_is_waiting(
    monkeypatch, station,
):
    _prepare_dirs(station)
    synthetic._states[station.id] = synthetic.State(
        mode="synth",
        track_id="t1",
        uri="http://navidrome/rest/stream?id=t1",
        line="Artist - Song t1",
        started_at=1_000.0,
        duration=100,
    )
    monkeypatch.setattr(
        synthetic, "time",
        SimpleNamespace(time=lambda: 1_045.0, monotonic=time.monotonic,
                        sleep=time.sleep),
    )
    monkeypatch.setattr(mixer, "all_rids", lambda: {1})
    monkeypatch.setattr(synthetic.queue, "push", lambda st, uri, line: True)
    monkeypatch.setattr(mixer, "wait_new_request", lambda before: 2)
    monkeypatch.setattr(mixer, "pending_rids", lambda st: ["2"])
    skipped = []
    monkeypatch.setattr(mixer, "skip", lambda st, codec=None: skipped.append(codec) or True)
    monkeypatch.setattr(mixer, "start", lambda st, codec=None: True)

    assert synthetic.go_live(station, "mp3") is True
    assert skipped == ["mp3"]


def test_always_pick_false_rotates_instead_of_picking(monkeypatch):
    from dataclasses import replace

    gated = replace(config.Station(id="gated", name="Gated"), always_pick=False)
    pooled = Pick(track=_track("p1"), reason="Rotation", strategy="random")
    monkeypatch.setattr(synthetic.store, "library", lambda: object())
    monkeypatch.setattr(
        synthetic.picker, "pick_next",
        lambda *a, **k: pytest.fail("a gated station must not pick off air"),
    )
    monkeypatch.setattr(synthetic, "_pick_from_pool", lambda st, lib: pooled)

    assert synthetic._choose(gated) is pooled


def test_enter_takes_the_live_track_from_the_ledger(monkeypatch, station):
    _prepare_dirs(station)
    station.now_file.write_text("Artist - Song t1\n", encoding="utf-8")
    monkeypatch.setattr(
        synthetic, "_current_from_ledger",
        lambda st, now: Pick(track=_track("t1", 120), reason="Ranker"),
    )
    monkeypatch.setattr(synthetic, "_current_from_now", lambda st, now: None)
    monkeypatch.setattr(synthetic, "_advance", lambda *a, **k: pytest.fail("must not pick"))

    synthetic.enter(station)

    state = synthetic._states[station.id]
    assert state.mode == "synth"
    assert state.track_id == "t1"
    assert state.duration == 120
    assert state.uri == _track("t1").uri

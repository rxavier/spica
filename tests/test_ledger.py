"""The pick log: what the picker chose, why, and the play ledger's re-announce."""

from __future__ import annotations

import json
import time

from spica import ledger, queue


def write(station, name: str, rows: list[dict]) -> None:
    path = station.history_file.with_suffix(name)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")


def stamp(seconds_ago: float) -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() - seconds_ago))


def test_a_restart_reannounce_is_collapsed(station):
    write(station, ".jsonl", [
        {"t": stamp(30), "id": "a" * 22, "artist": "A", "title": "same", "source": "dj"},
        {"t": stamp(5), "id": "a" * 22, "artist": "A", "title": "same", "source": "dj"},
    ])
    assert [entry["id"] for entry in queue.recent(station, 2)] == ["a" * 22]


def test_the_play_ledger_is_trimmed_to_its_tail(station, monkeypatch):
    monkeypatch.setattr(queue, "PLAYS_KEPT", 3)
    monkeypatch.setattr(queue, "PLAYS_MAX_BYTES", 10)
    for i in range(6):
        queue.record(station, f"t{i}", f"title {i}", f"artist {i}", "dj")
    lines = station.history_file.read_text(encoding="utf-8").splitlines()
    assert [json.loads(line)["title"] for line in lines] == [
        "title 3", "title 4", "title 5"]


def test_recent_picks_are_oldest_first(station):
    write(station, ".picks.jsonl", [
        {"t": stamp(9000), "id": "a" * 22, "title": "x", "reason": "old"},
        {"t": stamp(6000), "id": "b" * 22, "title": "y", "reason": "middle"},
        {"t": stamp(60), "id": "c" * 22, "title": "z", "reason": "new"},
    ])
    assert [p["reason"] for p in ledger.recent_picks(station, 2)] == ["middle", "new"]


def test_pick_for_matches_the_track_or_the_title(station):
    write(station, ".picks.jsonl", [
        {"t": stamp(60), "id": "a" * 22, "title": "Time Flies", "reason": "the ranker"},
    ])
    assert ledger.pick_for(station, "a" * 22)["reason"] == "the ranker"
    assert ledger.reason_for(station, title="time flies") == "the ranker"
    assert ledger.reason_for(station, title="something else") == ""
    assert ledger.pick_for(station, "b" * 22, "time flies") == {}, (
        "a different id with the same title is not that pick"
    )


def test_record_pick_keeps_the_strategy_and_coverage(station):
    queue.record_pick(station, "a" * 22, "x", "One", "the ranker",
                      detail={"strategy": "topk", "coverage": 0.81, "score": 2.5,
                              "ceiling": 3.0, "candidates": 120,
                              "penalties": ["genre"],
                              "top": [{"id": "a", "score": 2.5}]})
    entry = json.loads(station.history_file.with_suffix(".picks.jsonl").read_text())
    assert entry["strategy"] == "topk"
    assert entry["coverage"] == 0.81
    assert entry["score"] == 2.5
    assert entry["ceiling"] == 3.0
    assert entry["penalties"] == ["genre"]
    assert entry["candidates"] == 120
    assert entry["top"] == [{"id": "a", "score": 2.5}]


def test_a_pick_without_detail_logs_only_the_pick(station):
    queue.record_pick(station, "a" * 22, "x", "One", "random")
    entry = json.loads(station.history_file.with_suffix(".picks.jsonl").read_text())
    assert "strategy" not in entry and "coverage" not in entry


def test_ledger_stamps_round_trip_in_utc():
    raw = ledger.utc_stamp(1700000000)
    assert raw == "2023-11-14T22:13:20Z"
    assert ledger.parse_stamp(raw) == 1700000000
    assert ledger.parse_stamp("2023-11-14T23:13:20+01:00") == 1700000000
    assert ledger.parse_stamp("not a stamp") is None

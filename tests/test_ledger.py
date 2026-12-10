"""The ledgers: pick metadata, the play re-announce, and both files' bounded tails."""

from __future__ import annotations

import json
import time

from spica import ledger, queue
from spica.picker import memory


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
                      detail={"strategy": "topk", "coverage": 0.81, "score": 2.8,
                              "post": 2.1, "ceiling": 3.0, "year": 2003,
                              "artist_rank": 3,
                              "candidates": 120,
                              "penalty_detail": {"year": 0.6, "transition": 0.1},
                              "year_escape": True,
                              "penalties": ["genre"],
                              "top": [{"id": "a", "year": 2003, "raw": 2.8,
                                       "score": 2.5}]})
    entry = json.loads(station.history_file.with_suffix(".picks.jsonl").read_text())
    assert entry["strategy"] == "topk"
    assert entry["coverage"] == 0.81
    assert entry["score"] == 2.8
    assert entry["post"] == 2.1
    assert entry["ceiling"] == 3.0
    assert entry["year"] == 2003
    assert entry["artist_rank"] == 3
    assert entry["penalty_detail"] == {"year": 0.6, "transition": 0.1}
    assert entry["year_escape"] is True
    assert entry["penalties"] == ["genre"]
    assert entry["candidates"] == 120
    assert entry["top"] == [{"id": "a", "year": 2003, "raw": 2.8, "score": 2.5}]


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


def test_read_recent_grows_the_tail_until_it_has_the_picks(station):
    path = station.history_file
    path.parent.mkdir(parents=True, exist_ok=True)
    rows = [
        {"t": stamp(10_000 - i), "id": f"p{i:02d}", "artist": f"P{i}",
         "title": f"pick {i}", "source": "dj"}
        for i in range(40)
    ]
    rows += [
        {"t": stamp(9_000 - i), "id": f"r{i:03d}", "artist": f"R{i}",
         "title": f"rotation {i}", "source": "fallback_rotation"}
        for i in range(100)
    ]
    path.write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")

    recent = memory.read_recent(station, queued=[])

    assert len(recent.picks) == 40
    assert recent.picks[0]["id"] == "p00"


def test_the_pick_log_cap_holds_the_tail_it_keeps():
    entry = {
        "t": "2026-12-07T05:00:00Z", "id": "x" * 22,
        "title": "A Very Long Song Title That Goes On And On And On",
        "artist": "A Very Long Artist Name", "reason": "Ranker",
        "presence": "listening (page open)", "strategy": "topk",
        "coverage": 0.999, "score": 12.345, "ceiling": 13.456,
        "candidates": 1251, "penalties": ["artist", "transition"],
        "top": [{"id": "y" * 22, "artist": "A Very Long Artist Name",
                 "title": "A Very Long Song Title That Goes On And On",
                 "score": 12.345}
                for _ in range(64)],
    }
    line = json.dumps(entry, ensure_ascii=False) + "\n"
    assert queue.PICKS_KEPT * len(line.encode()) < queue.PICKS_MAX_BYTES

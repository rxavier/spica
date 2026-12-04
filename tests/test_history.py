"""The ledger: every airing is one row; no sets are grouped any more."""

from __future__ import annotations

from spica.web.shared import SOURCE_LABELS, history_blocks


def row(artist: str, title: str, source: str, stamp: str = "") -> dict:
    return {"artist": artist, "title": title, "source": source,
            "source_raw": source, "stamp": stamp, "clock": stamp[11:16]}


def test_every_airing_is_a_plain_row():
    rows = [
        row("B", "two", "dj", "2026-11-24T18:10:00Z"),
        row("A", "one", "fallback_rotation", "2026-11-24T18:05:00Z"),
    ]
    blocks = history_blocks(rows)
    assert [block["kind"] for block in blocks] == ["track", "track"]
    assert blocks[0]["row"]["artist"] == "B"


def test_the_ui_calls_a_queued_pick_a_pick():
    assert SOURCE_LABELS["dj"] == "Pick"
    assert SOURCE_LABELS["fallback_rotation"] == "Rotation"

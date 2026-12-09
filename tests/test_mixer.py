"""Reading the mixer's now-playing file."""

from __future__ import annotations

from spica import mixer


def test_now_tail_returns_a_whole_line(tmp_path):
    station = type("S", (), {"now_file": tmp_path / "now.txt"})()
    station.now_file.write_bytes(b"short\n" + b"x" * 5000 + b"\nlast line\n")
    assert mixer.now_tail(station) == "last line"

    station.now_file.write_bytes(b"first\nsecond partial")
    assert mixer.now_tail(station) == "first"


def test_pending_uris_unwraps_the_escaping_around_the_gain_annotation(monkeypatch):
    station = type("S", (), {"id": "example"})()
    replies = {
        "q_example.queue": "28",
        "request.metadata 28": (
            'status="ready"\n'
            'initial_uri="annotate:liq_amplify=\\"-10.9 dB\\":http://host/rest/stream?id=abc123"\n'
            'rid="28"\n'
        ),
    }
    monkeypatch.setattr(mixer, "command", lambda line, timeout=3.0: replies[line])
    assert mixer.pending_uris(station) == [
        'annotate:liq_amplify="-10.9 dB":http://host/rest/stream?id=abc123'
    ]
    assert mixer.queued_ids(station) == ["abc123"]

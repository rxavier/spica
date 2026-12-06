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
    station = type("S", (), {"id": "alt"})()
    replies = {
        "q_alt.queue": "28",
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


def test_reload_pool_asks_the_control_server(monkeypatch):
    station = type("S", (), {"id": "alt"})()
    sent: list[str] = []
    monkeypatch.setattr(
        mixer, "command", lambda line, timeout=3.0: sent.append(line) or "OK")
    assert mixer.reload_pool(station) is True
    assert sent == ["pool_alt.reload"]


def test_reload_pool_reports_a_refused_reload(monkeypatch):
    station = type("S", (), {"id": "alt"})()
    monkeypatch.setattr(
        mixer, "command", lambda line, timeout=3.0: "ERROR: no such source")
    assert mixer.reload_pool(station) is False


def test_reload_pool_is_best_effort_when_the_mixer_is_down(monkeypatch):
    station = type("S", (), {"id": "alt"})()

    def boom(line, timeout=3.0):
        raise OSError("no route")

    monkeypatch.setattr(mixer, "command", boom)
    assert mixer.reload_pool(station) is False


def test_reload_pool_if_empty_leaves_a_ready_playlist_alone(monkeypatch):
    station = type("S", (), {"id": "alt"})()
    sent: list[str] = []
    monkeypatch.setattr(
        mixer, "command",
        lambda line, timeout=3.0: sent.append(line) or "[ready] http://host/stream")
    assert mixer.reload_pool_if_empty(station) is False
    assert sent == ["pool_alt.next"]


def test_reload_pool_if_empty_recovers_an_empty_playlist(monkeypatch):
    station = type("S", (), {"id": "alt"})()
    replies = {"pool_alt.next": "", "pool_alt.reload": "OK"}
    monkeypatch.setattr(
        mixer, "command", lambda line, timeout=3.0: replies[line])
    assert mixer.reload_pool_if_empty(station) is True

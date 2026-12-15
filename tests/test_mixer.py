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


def test_write_now_advances_the_reader_past_synthetic_lines(tmp_path, monkeypatch):
    station = type("S", (), {"id": "synthetic-test", "now_file": tmp_path / "now.txt"})()
    station.now_file.write_text("Old - Song\n", encoding="utf-8")
    monkeypatch.setattr(mixer, "_NOW_OFFSET", {})

    mixer.write_now(station, "New - Track")

    assert mixer.now_lines(station) == []
    assert mixer.now_tail(station) == "New - Track"


def test_commands_share_one_telnet_connection(monkeypatch):
    class FakeSocket:
        def __init__(self):
            self.sent: list[bytes] = []
            self.replies = [b"28\r\nEND\r\n", b"784\r\nEND\r\n"]
            self.closed = False

        def settimeout(self, timeout):
            return None

        def sendall(self, data):
            self.sent.append(data)

        def recv(self, size):
            return self.replies.pop(0) if self.replies else b""

        def close(self):
            self.closed = True

    sock = FakeSocket()
    created: list[tuple] = []

    def fake_connect(addr, timeout=3.0):
        created.append(addr)
        return sock

    monkeypatch.setattr(mixer.config, "LIQ_TELNET", "mixer:1234")
    monkeypatch.setattr(mixer, "_session", None)
    monkeypatch.setattr(mixer, "_session_addr", None)
    monkeypatch.setattr(mixer.socket, "create_connection", fake_connect)

    assert mixer.command("q_example.queue", timeout=2.0) == "28"
    assert mixer.command("request.metadata 28", timeout=2.0) == "784"
    assert created == [("mixer", 1234)]
    assert sock.sent == [b"q_example.queue\n", b"request.metadata 28\n"]
    assert not sock.closed


def test_a_dropped_connection_is_reopened_once(monkeypatch):
    class FakeSocket:
        def __init__(self, reply: bytes, *, broken: bool = False):
            self.reply = reply
            self.broken = broken
            self.closed = False

        def settimeout(self, timeout):
            return None

        def sendall(self, data):
            if self.broken:
                raise BrokenPipeError("stale control connection")

        def recv(self, size):
            return self.reply

        def close(self):
            self.closed = True

    old = FakeSocket(b"28\r\nEND\r\n")
    fresh = FakeSocket(b"784\r\nEND\r\n")
    sockets = iter([old, fresh])

    monkeypatch.setattr(mixer.config, "LIQ_TELNET", "mixer:1234")
    monkeypatch.setattr(mixer, "_session", None)
    monkeypatch.setattr(mixer, "_session_addr", None)
    monkeypatch.setattr(mixer.socket, "create_connection", lambda *a, **k: next(sockets))

    assert mixer.command("q_example.queue") == "28"
    old.broken = True
    assert mixer.command("q_example.queue") == "784"
    assert old.closed
    assert not fresh.closed

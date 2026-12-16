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


def test_write_now_hands_back_unread_live_lines(tmp_path, monkeypatch):
    station = type("S", (), {"id": "pending-test", "now_file": tmp_path / "now.txt"})()
    station.now_file.write_text("Live - Aired\n", encoding="utf-8")
    station.now_file.with_suffix(".offset").write_text("0\n", encoding="utf-8")
    monkeypatch.setattr(mixer, "_NOW_OFFSET", {})

    pending = mixer.write_now(station, "Synthetic - Next")

    assert pending == ["Live - Aired"]
    assert mixer.now_tail(station) == "Synthetic - Next"


def test_skip_targets_the_staging_clock(monkeypatch):
    calls = []
    monkeypatch.setattr(
        mixer, "command",
        lambda line, timeout=3.0: calls.append(line) or "Done",
    )
    station = type("S", (), {"id": "test", "stream_set": ("mp3",)})()
    assert mixer.skip(station) is True
    assert calls == ["stage_test.skip"]


def test_wait_new_request_matches_the_pushed_uri(monkeypatch):
    meta = {
        1: 'status="ready"\ninitial_uri="http://old"',
        2: 'status="ready"\ninitial_uri="http://new"',
    }

    def fake_command(line, timeout=3.0):
        if line == "request.all":
            return "1 2"
        if line.startswith("request.metadata "):
            return meta[int(line.rsplit(" ", 1)[1])]
        raise AssertionError(line)

    monkeypatch.setattr(mixer, "command", fake_command)
    assert mixer.wait_new_request({1}, "http://new", timeout=0.5) == 2
    assert mixer.wait_new_request({1}, "http://missing", timeout=0.05) is None


def test_a_stale_control_session_returns_none_from_all_rids(monkeypatch):
    def broken(line, timeout=3.0):
        raise OSError("mixer down")

    monkeypatch.setattr(mixer, "command", broken)
    assert mixer.all_rids() is None
    assert mixer.wait_new_request(set(), "annotate:liq_cue_in=1:http://x", timeout=0.01) is None


def test_rotation_keeps_the_current_line_and_its_mtime(tmp_path, monkeypatch):
    station = type("S", (), {"id": "rotation-test", "now_file": tmp_path / "now.txt"})()
    old_mtime = 1_000_000.0
    # Over the rotation threshold, then one more unread line.
    station.now_file.write_text("A - B\n" * 100_000, encoding="utf-8")
    station.now_file.write_text(station.now_file.read_text(encoding="utf-8") + "C - D\n", encoding="utf-8")
    import os
    os.utime(station.now_file, (old_mtime, old_mtime))
    monkeypatch.setattr(mixer, "_NOW_OFFSET", {"rotation-test": 0})

    lines = mixer.now_lines(station)

    assert lines[0] == "A - B" and lines[-1] == "C - D"
    assert mixer.now_tail(station) == "C - D"
    assert station.now_file.stat().st_mtime == old_mtime
    assert mixer.now_lines(station) == []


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

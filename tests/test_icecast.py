"""The status reader survives one malformed mount."""

from __future__ import annotations

from spica import icecast


class _Response:
    def __init__(self, payload: dict) -> None:
        self.payload = payload

    def raise_for_status(self) -> None:
        return None

    def json(self) -> dict:
        return self.payload


class _Client:
    def __init__(self, payload: dict) -> None:
        self.payload = payload
        self.calls = 0

    def get(self, url: str) -> _Response:
        self.calls += 1
        return _Response(self.payload)


def test_a_bad_listener_count_does_not_drop_the_snapshot(monkeypatch):
    client = _Client({
        "icestats": {"source": [
            {"listenurl": "http://mixer:8000/example", "listeners": "not-a-number",
             "title": "Artist - Song"},
            {"listenurl": "http://mixer:8000/all", "listeners": "3"},
        ]}
    })
    monkeypatch.setattr(icecast, "_client", client)

    states = icecast.refresh()

    assert states["/example"].listeners == 0
    assert states["/example"].title == "Artist - Song"
    assert states["/all"].listeners == 3
    assert client.calls == 1


def test_refresh_reuses_one_client(monkeypatch):
    client = _Client({"icestats": {"source": {"listenurl": "http://mixer:8000/all",
                                               "listeners": 2}}})
    monkeypatch.setattr(icecast, "_client", client)

    icecast.refresh()
    icecast.refresh()

    assert client.calls == 2


def test_starting_the_refresher_twice_starts_one_thread(monkeypatch):
    started: list[object] = []

    class _Thread:
        def __init__(self, *args, **kwargs) -> None:
            self.args = args
            self.alive = False
            started.append(self)

        def start(self) -> None:
            self.alive = True

        def is_alive(self) -> bool:
            return self.alive

    monkeypatch.setattr(icecast, "_thread", None)
    monkeypatch.setattr(icecast.threading, "Thread", _Thread)

    icecast.start_refresher()
    icecast.start_refresher()

    assert len(started) == 1

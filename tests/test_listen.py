"""The stream relay and the station-level surfaces around it.

Two things are easy to break and hard to notice: a relay that does not pass ICY
metadata through (players show a station but never a track), and playlists whose
shape only one player understands. These tests pin both.
"""

from __future__ import annotations

from types import SimpleNamespace

import httpx
import pytest
from fastapi.testclient import TestClient

import spica.web.listen as listen
from spica import app as application
from spica import config, icecast, mixer, presence, store
from tests.factories import configure_console

STATIONS = {
    "stations": [
        {
            "id": "example",
            "name": "Example",
            "tagline": "Example radio",
            "tags": ["indie", "alternative"],
            "language": "en",
            "country": "GB",
        }
    ]
}


class FakeUpstream:
    def __init__(self, *, headers=None, chunks=(), status_code=200):
        self.status_code = status_code
        self.headers = httpx.Headers(headers or {})
        self._chunks = chunks
        self.closed = False

    async def aiter_raw(self):
        for chunk in self._chunks:
            yield chunk

    async def aclose(self):
        self.closed = True


class FakeClient:
    request: dict | None = None
    upstream: FakeUpstream | None = None

    def __init__(self, *args, **kwargs):
        pass

    def build_request(self, method, url, headers=None):
        FakeClient.request = {"method": method, "url": url, "headers": dict(headers or {})}
        return FakeClient.request

    async def send(self, request, stream=False):
        return FakeClient.upstream

    async def aclose(self):
        pass


@pytest.fixture
def relay(monkeypatch, tmp_path):
    configure_console(monkeypatch, tmp_path, STATIONS)
    monkeypatch.setattr(config, "PUBLIC_URL", "https://radio.example")
    monkeypatch.setattr(mixer, "start", lambda st, codec: None)
    monkeypatch.setattr(
        icecast, "refresh",
        lambda: {"/example.mp3": icecast.MountState("/example.mp3", 0, "")},
    )
    monkeypatch.setattr(presence, "relay_open", lambda *a, **k: "token")
    monkeypatch.setattr(presence, "relay_tick", lambda *a, **k: None)
    monkeypatch.setattr(presence, "relay_close", lambda *a, **k: None)
    monkeypatch.setattr(listen, "httpx", SimpleNamespace(AsyncClient=FakeClient))
    client = TestClient(application.app)
    yield client
    store.reset()


def test_the_relay_asks_icecast_for_metadata_and_returns_it(relay):
    FakeClient.upstream = FakeUpstream(
        headers={
            "icy-metaint": "16000",
            "icy-br": "192",
            "icy-description": "Example radio",
            "icy-genre": "indie, alternative",
            "icy-url": "https://radio.example/s/example",
            "ice-audio-info": "channels=2;samplerate=48000;bitrate=192",
        },
        chunks=[b"abc", b"def"],
    )

    response = relay.get("/listen/example", headers={"Icy-MetaData": "1"})

    assert response.status_code == 200
    assert response.content == b"abcdef"
    assert FakeClient.request["headers"] == {"Icy-MetaData": "1"}
    assert response.headers["icy-metaint"] == "16000"
    assert response.headers["icy-br"] == "192"
    assert response.headers["icy-description"] == "Example radio"
    assert response.headers["icy-genre"] == "indie, alternative"
    assert response.headers["icy-url"] == "https://radio.example/s/example"
    assert response.headers["ice-audio-info"].startswith("channels=2")
    assert response.headers["access-control-allow-origin"] == "*"


def test_the_relay_does_not_ask_for_metadata_the_client_did_not_want(relay):
    FakeClient.upstream = FakeUpstream(
        headers={"ice-audio-info": "channels=2;bitrate=192"}, chunks=[b"audio"]
    )

    response = relay.get("/listen/example")

    assert FakeClient.request["headers"] == {}
    assert "icy-metaint" not in response.headers
    assert response.headers["ice-audio-info"].startswith("channels=2")
    assert response.content == b"audio"


def test_the_relay_preflight_allows_icy_headers(relay):
    response = relay.options("/listen/example")

    assert response.status_code == 204
    assert response.headers["access-control-allow-origin"] == "*"
    assert "Icy-MetaData" in response.headers["access-control-allow-headers"]


def test_a_client_that_asks_for_zero_metadata_is_left_alone(relay):
    FakeClient.upstream = FakeUpstream(chunks=[b"audio"])

    relay.get("/listen/example", headers={"Icy-MetaData": "0"})

    assert FakeClient.request["headers"] == {}


def test_icy_header_text_is_byte_preserving():
    assert listen.header_text("Café · 中").encode("latin-1") == "Café · 中".encode("utf-8")
    assert listen.header_text("one\r\ntwo").encode("latin-1") == b"onetwo"

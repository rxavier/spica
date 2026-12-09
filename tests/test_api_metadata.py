"""The JSON surfaces: /status and the AzuraCast-shaped compatibility route."""

from __future__ import annotations

import json
import os
import time

import pytest
from fastapi.testclient import TestClient

from spica import app as application
from spica import config, ledger, mixer, store
from tests.factories import TRACK_COLUMNS, configure_console, insert_tracks

STATIONS = {
    "stations": [
        {
            "id": "example",
            "name": "Example",
            "tagline": "Example radio",
            "tags": ["indie", "post-punk"],
            "language": "en",
            "country": "GB",
        }
    ]
}

TRACKS = [
    # id, uri, title, artist, album, album_id, track_no, year, genre, duration,
    # album_artist, album_artist_key
    ("t1", "http://n/t1.flac", "One", "A", "Record", "alb1", 1, 2020, "rock", 200, "A", "a"),
    ("t2", "http://n/t2.flac", "Two", "B", "Record", "alb1", 2, 2020, "rock", 240, "B", "b"),
    ("t3", "http://n/t3.flac", "Three", "C", "Record", "alb1", 3, 2020, "rock", 180, "C", "c"),
]


@pytest.fixture
def api(monkeypatch, tmp_path):
    _, state = configure_console(monkeypatch, tmp_path, STATIONS)
    monkeypatch.setattr(config, "PUBLIC_URL", "https://radio.example")
    monkeypatch.setattr(config, "INDEXABLE", False)
    insert_tracks(store.conn(), TRACKS, columns=TRACK_COLUMNS)

    # The mixer stamps now_file at track start; its mtime is the honest start time,
    # unlike the 20-second ledger tick. The history is relative to now so the test
    # does not depend on the wall clock.
    fired = time.time() - 120
    now_file = state / "now" / "example.txt"
    now_file.parent.mkdir(parents=True, exist_ok=True)
    now_file.write_text("B - Two\n", encoding="utf-8")
    os.utime(now_file, (fired, fired))

    history = state / "history" / "example.jsonl"
    history.parent.mkdir(parents=True, exist_ok=True)
    history.write_text(
        "".join(
            json.dumps(row) + "\n"
            for row in (
                {"t": ledger.utc_stamp(fired - 300), "id": "t1", "title": "One",
                 "artist": "A", "source": "dj", "why": ""},
                {"t": ledger.utc_stamp(fired + 20), "id": "t2", "title": "Two",
                 "artist": "B", "source": "dj", "why": ""},
            )
        ),
        encoding="utf-8",
    )
    monkeypatch.setattr(mixer, "queued_ids", lambda st: ["t3"])
    client = TestClient(application.app)
    yield client
    store.reset()


def test_status_carries_identity_timing_and_history(api):
    station = api.get("/status").json()["stations"]["example"]

    assert station["description"] == "Example radio"
    assert station["genres"] == ["indie", "post-punk"]
    assert station["language"] == "en"
    assert station["country"] == "GB"
    assert station["artist"] == "B"
    assert station["title"] == "Two"
    assert station["duration"] == 240
    assert abs(station["elapsed"] - 120) <= 2
    assert abs(ledger.parse_stamp(station["started_at"]) - (time.time() - 120)) <= 3
    assert station["streams"][0]["url"] == "https://radio.example/listen/example"
    assert station["next"]["title"] == "Three"
    assert station["history"][0]["title"] == "Two"
    # The current row is corrected to the mixer start, not the late ledger stamp.
    assert station["history"][0]["played_at"] == station["started_at"]
    assert station["history"][1]["title"] == "One"


def test_timing_falls_back_to_the_ledger_without_a_now_file(api):
    (config.STATE_DIR / "now" / "example.txt").unlink()

    station = api.get("/status").json()["stations"]["example"]

    # Without the now file the ledger is the only witness, and it is 20 s late.
    assert abs(station["elapsed"] - 100) <= 2
    assert station["history"][0]["played_at"] == station["started_at"]


def test_the_compat_route_has_the_fields_azuracast_clients_read(api):
    body = api.get("/api/nowplaying/example").json()

    assert body["station"]["listen_url"] == "https://radio.example/listen/example"
    assert body["station"]["playlist_pls_url"] == "https://radio.example/example.pls"
    assert body["station"]["playlist_m3u_url"] == "https://radio.example/example.m3u"
    assert body["station"]["is_public"] is True
    assert body["station"]["mounts"][0]["url"] == "https://radio.example/listen/example"
    assert body["station"]["mounts"][0]["path"] == "/example.mp3"
    assert body["station"]["mounts"][0]["listeners"] == 0
    assert body["live"]["art"] is None
    assert body["now_playing"]["song"]["title"] == "Two"
    assert body["now_playing"]["song"]["artist"] == "B"
    assert body["now_playing"]["song"]["text"] == "B - Two"
    assert body["now_playing"]["sh_id"] == 0
    assert body["now_playing"]["playlist"] == ""
    assert "/art/alb1" in body["now_playing"]["song"]["art"]
    assert body["now_playing"]["duration"] == 240
    assert abs(body["now_playing"]["elapsed"] - 120) <= 2
    assert isinstance(body["now_playing"]["played_at"], int)
    assert body["song_history"][0]["played_at"] == body["now_playing"]["played_at"]
    assert body["playing_next"]["song"]["title"] == "Three"
    assert body["playing_next"]["song"]["text"] == "C - Three"
    assert body["song_history"][0]["song"]["title"] == "Two"
    assert body["is_online"] is False
    assert body["live"]["is_live"] is False


def test_the_compat_collection_returns_one_entry_per_station(api):
    body = api.get("/api/nowplaying").json()

    assert isinstance(body, list)
    assert [entry["station"]["id"] for entry in body] == ["example"]

"""Playlists, logos and the stream-meta file.

The shapes here are contracts with players, not decoration: some players read only
`#EXTINF:-1,Name` and PLS `Title1=`, Kodi reads the `tvg-*` attributes, and a
directory reads `streaminfo.json` from `<icy-url>/streaminfo.json`.
"""

from __future__ import annotations

import json

import pytest
from fastapi.testclient import TestClient

from spica import app as application
from spica import config, store
from tests.factories import configure_console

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


@pytest.fixture
def media(monkeypatch, tmp_path):
    cfg, _ = configure_console(monkeypatch, tmp_path, STATIONS)
    monkeypatch.setattr(config, "PUBLIC_URL", "https://radio.example")
    monkeypatch.setattr(config, "INDEXABLE", False)
    client = TestClient(application.app)
    yield client, cfg
    store.reset()


def station_item(cfg, station_id="example"):
    items = json.loads((cfg / "stations.json").read_text(encoding="utf-8"))["stations"]
    return next(item for item in items if item["id"] == station_id)


def test_the_single_station_m3u_is_the_plain_shape_simple_players_read(media):
    client, _ = media
    text = client.get("/example.m3u").text

    assert text == "#EXTM3U\n#EXTINF:-1,Example\nhttps://radio.example/listen/example\n"


def test_the_all_stations_m3u_carries_logos_groups_and_radio_flag(media):
    client, _ = media
    text = client.get("/stations.m3u").text

    assert 'tvg-id="example"' in text
    assert 'tvg-name="Example"' in text
    assert 'tvg-logo="https://radio.example/logo/example.png"' in text
    assert 'group-title="indie"' in text
    assert 'radio="true"' in text
    assert "http://" not in text


def test_pls_names_the_station_and_the_stream(media):
    client, _ = media
    text = client.get("/example.pls").text

    assert "Title1=Example" in text
    assert "File1=https://radio.example/listen/example" in text
    assert "Length1=-1" in text


def test_xspf_carries_the_title_image_and_homepage(media):
    client, _ = media
    text = client.get("/example.xspf").text

    assert "<title>Example</title>" in text
    assert "<image>https://radio.example/logo/example.png</image>" in text
    assert "<info>https://radio.example/s/example</info>" in text


def test_the_streaminfo_file_uses_the_station_fields_and_is_private_by_default(media):
    client, _ = media
    body = client.get("/s/example/streaminfo.json").json()

    assert body["icy-version"] == 2
    assert body["icy-name"] == "Example"
    assert body["icy-description"] == "Example radio"
    assert body["icy-genre"] == "indie, post-punk"
    assert body["icy-language-codes"] == "en"
    assert body["icy-country-code"] == "GB"
    assert body["icy-main-stream-url"] == "https://radio.example/listen/example"
    assert body["icy-logo"] == "https://radio.example/logo/example.png"
    assert body["icy-index-metadata"] == 0
    assert body["icy-do-not-index"] == 1


def test_the_streaminfo_file_can_opt_into_indexing(media, monkeypatch):
    client, _ = media
    monkeypatch.setattr(config, "INDEXABLE", True)

    body = client.get("/s/example/streaminfo.json").json()

    assert body["icy-index-metadata"] == 1
    assert body["icy-do-not-index"] == 0


def test_an_uploaded_logo_is_served_at_the_stable_url(media):
    client, cfg = media
    image = b"\x89PNG\r\n\x1a\n" + b"0" * 24
    logos = cfg / "logos"
    logos.mkdir()
    (logos / "abc123.png").write_bytes(image)
    item = station_item(cfg)
    item["logo"] = "logos/abc123.png"
    (cfg / "stations.json").write_text(
        json.dumps({"stations": [item]}), encoding="utf-8"
    )
    store.reload_stations()

    response = client.get("/logo/example.png")

    assert response.status_code == 200
    assert response.headers["content-type"] == "image/png"
    assert response.content == image


def test_an_external_logo_redirects(media):
    client, cfg = media
    item = station_item(cfg)
    item["logo"] = "https://cdn.example/example.png"
    (cfg / "stations.json").write_text(
        json.dumps({"stations": [item]}), encoding="utf-8"
    )
    store.reload_stations()

    response = client.get("/logo/example.png", follow_redirects=False)

    assert response.status_code == 302
    assert response.headers["location"] == "https://cdn.example/example.png"


def test_without_a_logo_the_stable_url_still_answers(media):
    client, _ = media

    response = client.get("/logo/example.png")

    assert response.status_code == 200
    assert response.headers["content-type"] == "image/png"


def test_a_logo_path_cannot_escape_the_config_dir(media):
    client, cfg = media
    item = station_item(cfg)
    item["logo"] = "../../etc/passwd"
    (cfg / "stations.json").write_text(
        json.dumps({"stations": [item]}), encoding="utf-8"
    )
    store.reload_stations()

    response = client.get("/logo/example.png")

    assert response.status_code == 200
    assert response.headers["content-type"] == "image/png"
    assert response.content != b"root:"
    assert response.content.startswith(b"\x89PNG")

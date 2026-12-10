"""The admin console: who gets in, what renders, and what the writes actually write.

This is the surface that changes the station — stations, the prompt, settings, the
listener queue — and until now none of it was covered. The app is driven through
Starlette's TestClient without its lifespan, so the pick loop never starts and nothing
reaches Icecast, the mixer or a model. Config and state point at `tmp_path`.
"""

from __future__ import annotations

import json

import pytest
from fastapi.testclient import TestClient

from spica import app as application
from spica import auth, config, genres, icecast, jobs, ledger, mixer, pool, queue, store
from tests.factories import configure_console, insert_track, insert_tracks

PASSWORD = "let-me-in"

STATIONS = {
    "stations": [
        {
            "id": "example",
            "name": "Example",
            "include_genres": ["Rock"],
        },
        {"id": "library", "name": "Everything"},
    ]
}


@pytest.fixture
def console(monkeypatch, tmp_path):
    cfg, state = configure_console(monkeypatch, tmp_path, STATIONS, password=PASSWORD)
    client = TestClient(application.app)
    yield client, cfg, state
    store.reset()


def login(client):
    response = client.post("/admin/login", data={"password": PASSWORD}, follow_redirects=False)
    assert response.status_code == 303
    return client


def test_admin_picker_fallbacks_match_the_station_defaults():
    from spica.web.admin_stations import _pick_k, _pick_temperature
    assert _pick_k("") == config.DEFAULT_PICK_K
    assert _pick_k("nope") == config.DEFAULT_PICK_K
    assert _pick_k("501") == config.DEFAULT_PICK_K
    assert _pick_temperature("") == config.DEFAULT_PICK_TEMPERATURE
    assert _pick_temperature("nope") == config.DEFAULT_PICK_TEMPERATURE


def saved_stations(cfg):
    return json.loads((cfg / "stations.json").read_text(encoding="utf-8"))["stations"]


# --- who gets in ---------------------------------------------------------------


def test_the_console_refuses_a_stranger(console):
    client, _, _ = console
    response = client.get("/admin", follow_redirects=False)
    assert response.status_code == 303
    assert response.headers["location"] == "/admin/login"


def test_a_wrong_password_is_401_and_sets_nothing(console):
    client, _, _ = console
    response = client.post("/admin/login", data={"password": "nope"}, follow_redirects=False)
    assert response.status_code == 401
    assert auth.COOKIE not in response.cookies


def test_the_right_password_opens_the_console(console):
    client, _, _ = console
    login(client)
    assert client.get("/admin").status_code == 200


def test_a_tampered_cookie_is_refused(console):
    client, _, _ = console
    client.cookies.set(auth.COOKIE, "admin|99999999999|deadbeef")
    response = client.get("/admin", follow_redirects=False)
    assert response.status_code == 303


def test_logging_out_closes_the_door(console):
    client, _, _ = console
    login(client)
    assert client.post("/admin/logout", follow_redirects=False).status_code == 303
    assert client.get("/admin", follow_redirects=False).status_code == 303


# --- what renders --------------------------------------------------------------


@pytest.mark.parametrize(
    "url",
    [
        "/",
        "/s/example",
        "/s/example/history",
        "/admin",
        "/admin/queue",
        "/admin/library",
        "/admin/genres",
        "/admin/stations",
        "/admin/stations/example",
    ],
)
def test_every_page_renders(console, url):
    client, _, _ = console
    login(client)
    response = client.get(url)
    assert response.status_code == 200
    assert response.text, "a page that renders empty is a broken template"


def test_the_coverage_endpoint_answers(console):
    client, _, _ = console
    response = client.get("/coverage")
    assert response.status_code == 200
    assert {"genres", "years", "popularity"} <= set(response.json())



def test_the_ledger_is_one_row_per_airing(console):
    client, _, state = console
    history = state / "history" / "example.jsonl"
    history.parent.mkdir(parents=True, exist_ok=True)
    rows = [
        {"t": "2026-11-24T18:00:00Z", "id": "c", "title": "Rotation", "artist": "C",
         "source": "fallback_rotation", "why": ""},
        {"t": "2026-11-24T18:05:00Z", "id": "a", "title": "One", "artist": "A",
         "source": "dj", "why": "the ranker"},
    ]
    history.write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")

    page = client.get("/s/example").text
    assert "Rotation" in page
    assert "One" in page
    assert "Pick" in page
    assert "DJ set" not in page


def test_an_unknown_station_is_404_not_a_traceback(console):
    client, _, _ = console
    login(client)
    assert client.get("/admin/stations/ghost").status_code == 404


# --- what the writes write -----------------------------------------------------




def test_a_new_station_lands_in_stations_json(console):
    client, cfg, _ = console
    login(client)
    response = client.post(
        "/admin/new-station",
        data={"name": "Late Shift", "new_id": "late"},
        follow_redirects=False,
    )
    assert response.status_code == 303
    ids = [item["id"] for item in saved_stations(cfg)]
    assert "late" in ids


def test_a_new_station_needs_an_id_it_can_use(console):
    client, cfg, _ = console
    login(client)
    before = saved_stations(cfg)
    response = client.post(
        "/admin/new-station", data={"name": "???", "new_id": ""}, follow_redirects=False
    )
    assert response.status_code == 303
    assert saved_stations(cfg) == before


def test_editing_a_station_keeps_the_rest_of_the_rack(console):
    client, cfg, _ = console
    login(client)
    client.post("/admin/stations/example", data={"name": "Example"})
    stations = {item["id"]: item for item in saved_stations(cfg)}
    assert stations["example"]["tagline"] == ""
    assert "library" in stations, "saving one station must not drop another"


def test_editing_a_station_saves_repeat_penalties_and_durations(console):
    client, cfg, _ = console
    login(client)
    client.post(
        "/admin/stations/example",
        data={"name": "Example",
              "always_pick": "on",
              "penalize_artist": "on", "exclude_instrumental": "on",
              "penalize_transition": "on", "min_duration": "90",
              "max_duration": "600", "min_popularity": "10",
              "max_popularity": "90"},
    )
    stations = {item["id"]: item for item in saved_stations(cfg)}
    example = stations["example"]
    assert example["always_pick"] is True
    assert example["penalize_artist"] is True
    assert example["penalize_genre"] is False
    assert example["exclude_instrumental"] is True
    assert example["penalize_transition"] is True
    assert example["min_duration"] == 90
    assert example["max_duration"] == 600
    assert example["min_popularity"] == 10
    assert example["max_popularity"] == 90


def test_unchecking_always_programming_is_saved(console):
    client, cfg, _ = console
    login(client)
    client.post("/admin/stations/example", data={"name": "Example"})
    example = {item["id"]: item for item in saved_stations(cfg)}["example"]
    assert example["always_pick"] is False


def test_deleting_a_station_removes_it_and_only_it(console):
    client, cfg, _ = console
    login(client)
    client.post("/admin/stations/example/delete")
    ids = [item["id"] for item in saved_stations(cfg)]
    assert "example" not in ids
    assert "library" in ids



def _write_pick(state, station_id, **entry):
    path = state / "history" / f"{station_id}.picks.jsonl"
    path.parent.mkdir(parents=True, exist_ok=True)
    base = {"t": "2026-11-17T19:25:10Z", "id": "t1", "title": "Title",
            "artist": "Artist", "reason": "Because."}
    base.update(entry)
    path.write_text(json.dumps(base) + "\n", encoding="utf-8")


def test_admin_lands_on_stations(console):
    client, _, _ = console
    login(client)
    response = client.get("/admin", follow_redirects=False)
    assert response.status_code == 303
    assert response.headers["location"] == "/admin/stations"


def test_the_queue_has_station_tabs_and_the_pick_detail(console):
    client, _, state = console
    login(client)
    _write_pick(state, "example", strategy="topk",
                penalties=["genre", "transition", "fragment chain"], year_escape=True,
                year=2003, score=2.8, post=2.1, ceiling=3.0,
                artist_rank=3,
                penalty_detail={"genre": 0.4, "transition": 0.3, "fragment chain": 0.0},
                top=[{"id": "t1", "artist": "Artist", "title": "Title",
                      "year": 2003, "raw": 2.8, "score": 1.5}])
    page = client.get("/admin/queue?station=example").text
    assert "?station=library" in page and "?station=example" in page
    assert "2026-11-17" in page
    assert "selection: topk" in page
    assert "1.500" in page
    assert "raw 2.800" in page
    assert "post 2.100" in page
    assert "best raw 3.000" in page
    assert "Title (2003)" in page
    assert "costs:" in page
    assert "genre 0.400" in page
    assert "What's next" in page
    assert "penalties evaluated: genre, transition, fragment chain" in page
    assert "fragment chain 0.000" in page
    assert "year escape: fired" in page
    assert "artist seat: rank 3" in page
    assert "was embedded" not in page
    assert "candidates" not in page


def test_the_library_names_each_job_and_the_current_offer(console):
    client, _, _ = console
    login(client)
    page = client.get("/admin/library").text
    for phrase in ("How the picker works", "What the picker knows", "Fetch MB",
                   "Years", "Fetch years", "top rank scores",
                   "max rank score", "Audio analysis", "Analyze"):
        assert phrase in page, phrase
    assert "Navidrome reports" not in page
    assert "Rebuild the library index" not in page
    assert "Similarity" not in page



def _seed_artists(conn, count):
    with conn:
        insert_tracks(
            conn,
            [
                (f"t{i:03d}", f"http://navidrome/{i}", f"Track {i}",
                 f"Artist {i:03d}", f"Artist {i:03d}", f"al{i:03d}", f"Artist {i:03d}")
                for i in range(1, count + 1)
            ],
            columns=("id", "uri", "title", "artist", "album", "album_id", "album_artist"),
        )


def test_the_station_artist_list_searches_and_pages(console):
    client, _, _ = console
    login(client)
    _seed_artists(store.conn(), 35)

    match = client.get("/admin/stations/example/artists?q=artist%20035").text
    assert "Artist 035" in match
    assert "Artist 034" not in match

    second = client.get("/admin/stations/example/artists?page=2").text
    assert "page 2 of 2" in second
    assert "Artist 031" in second
    assert "Artist 001" not in second


def test_the_station_page_keeps_the_artist_dropdowns_and_shows_the_full_list(console):
    client, _, _ = console
    login(client)
    _seed_artists(store.conn(), 2)

    page = client.get("/admin/stations/example").text
    assert "data-multiselect" in page, "the include/exclude dropdowns stay"
    assert "station-artist-results" in page
    assert "Artist 001" in page and "Artist 002" in page
    assert 'data-exclude-artist="Artist 001"' in page


def test_the_station_artist_list_groups_by_album_artist(console):
    client, _, _ = console
    login(client)
    conn = store.conn()
    _seed_artists(conn, 2)
    with conn:
        insert_track(
            conn, id="guest", uri="http://navidrome/guest", title="Guest Track",
            artist="Guest Credit", album="Artist 001", album_id="al001",
            album_artist="Artist 001",
        )

    page = client.get("/admin/stations/example/artists").text
    assert "Artist 001" in page
    assert "Guest Credit" not in page

    form = client.get("/admin/stations/example").text
    assert "Guest Credit" not in form


def test_an_unauthenticated_write_is_401_not_a_login_page(console):
    client, _, _ = console
    response = client.post("/admin/jobs", data={"kind": "refresh"}, follow_redirects=False)
    assert response.status_code == 401




def test_the_library_shows_years_without_pausing_analysis(console, monkeypatch):
    client, _, _ = console
    insert_track(
        store.conn(), id="a", uri="http://navidrome/a.flac", title="A",
        artist="Band", album="Record", album_id="al", album_artist="Band",
        mbz_album="rel-1", duration=200, year=0,
    )
    monkeypatch.setattr(jobs, "_coverage_cache", None)
    login(client)

    library = client.get("/admin/library").text
    assert "Fetch years" in library
    assert "Automatic audio analysis is paused" not in library
    assert "Automatic audio analysis is paused" not in client.get("/admin/stations").text


def test_the_station_form_saves_identity_fields(console):
    client, cfg, _ = console
    login(client)
    client.post(
        "/admin/stations/example",
        data={
            "name": "Example",
            "tagline": "Example radio",
            "tags": "indie, post-punk",
            "language": "en",
            "country": "gb",
        },
    )

    example = {item["id"]: item for item in saved_stations(cfg)}["example"]
    assert example["tagline"] == "Example radio"
    assert example["tags"] == ["indie", "post-punk"]
    assert example["language"] == "en"
    assert example["country"] == "GB"


def test_a_station_logo_is_uploaded_served_and_removed(console):
    client, cfg, _ = console
    login(client)
    image = b"\x89PNG\r\n\x1a\n" + b"0" * 24

    response = client.post(
        "/admin/stations/example/logo",
        files={"logo": ("logo.png", image, "image/png")},
        data={"action": "upload"},
        follow_redirects=False,
    )

    assert response.status_code == 303
    example = {item["id"]: item for item in saved_stations(cfg)}["example"]
    assert example["logo"].startswith("logos/")
    served = client.get("/logo/example.png")
    assert served.status_code == 200
    assert served.content == image

    client.post(
        "/admin/stations/example/logo",
        data={"action": "delete"},
        follow_redirects=False,
    )
    example = {item["id"]: item for item in saved_stations(cfg)}["example"]
    assert example["logo"] == ""
    assert not any((cfg / "logos").glob("*.png"))


def test_a_station_logo_must_be_an_image(console):
    client, cfg, _ = console
    login(client)

    client.post(
        "/admin/stations/example/logo",
        files={"logo": ("notes.txt", b"not an image", "text/plain")},
        data={"action": "upload"},
        follow_redirects=False,
    )

    example = {item["id"]: item for item in saved_stations(cfg)}["example"]
    assert example.get("logo", "") == ""


def test_the_station_form_exposes_identity_and_listen_links(console):
    client, _, _ = console
    login(client)

    page = client.get("/admin/stations/example").text

    assert 'name="tagline"' in page
    assert 'name="tags"' in page
    assert 'name="language"' in page
    assert 'name="country"' in page
    assert "/example.pls" in page
    assert "All stations (M3U)" in page


def test_the_station_page_has_open_graph_and_a_station_favicon(console):
    client, _, _ = console
    page = client.get("/s/example").text

    assert 'property="og:title"' in page
    assert 'property="og:url"' in page
    assert 'href="/logo/example.png"' in page

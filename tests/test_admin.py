"""The admin console: who gets in, what renders, and what the writes actually write.

This is the surface that changes the station — stations, the prompt, settings, the
listener queue — and until now none of it was covered. The app is driven through
Starlette's TestClient without its lifespan, so the pick loop never starts and nothing
reaches Icecast, the mixer or a model. Config and state point at `tmp_path`.
"""

from __future__ import annotations

import json
import re

import pytest
from fastapi.testclient import TestClient

from spica import app as application
from spica import auth, config, features, genres, icecast, jobs, ledger, mixer, pool, queue, store
from spica import tags as tag_store
from spica.queries import tags as tag_queries
from tests.factories import configure_console, insert_track, insert_tracks

PASSWORD = "let-me-in"

STATIONS = {
    "stations": [
        {
            "id": "alt",
            "name": "Alternative",
        },
        {"id": "all", "name": "All of it"},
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
        "/s/alt",
        "/s/alt/history",
        "/admin",
        "/admin/queue",
        "/admin/library",
        "/admin/genres",
        "/admin/stations",
        "/admin/stations/alt",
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
    history = state / "history" / "alt.jsonl"
    history.parent.mkdir(parents=True, exist_ok=True)
    rows = [
        {"t": "2026-11-24T18:00:00Z", "id": "c", "title": "Rotation", "artist": "C",
         "source": "fallback_rotation", "why": ""},
        {"t": "2026-11-24T18:05:00Z", "id": "a", "title": "One", "artist": "A",
         "source": "dj", "why": "the ranker"},
    ]
    history.write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")

    page = client.get("/s/alt").text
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
    client.post("/admin/stations/alt", data={"name": "Alternative"})
    stations = {item["id"]: item for item in saved_stations(cfg)}
    assert stations["alt"]["tagline"] == ""
    assert "all" in stations, "saving one station must not drop another"


def test_editing_a_station_saves_the_picker_flags(console):
    client, cfg, _ = console
    login(client)
    client.post(
        "/admin/stations/alt",
        data={"name": "Alternative",
              "always_pick": "on",
              "penalize_artist": "on",
              "penalize_transition": "on"},
    )
    stations = {item["id"]: item for item in saved_stations(cfg)}
    alt = stations["alt"]
    assert alt["always_pick"] is True
    assert alt["penalize_artist"] is True
    assert alt["penalize_genre"] is False
    assert alt["penalize_transition"] is True


def test_the_range_filters_are_saved_as_station_cuts(console):
    client, cfg, _ = console
    login(client)
    _seed_energy(store.conn())

    response = client.post(
        "/admin/stations/alt",
        data={"name": "Alternative",
              "year_min": "2000", "year_max": "2010",
              "duration_min": "150", "duration_max": "250",
              "energy_min": "0.8"},
    )
    assert 'hx-swap-oob="true"' in response.text
    assert "lineup-stats" in response.text

    alt = {item["id"]: item for item in saved_stations(cfg)}["alt"]
    assert alt["year_from"] == 2000
    assert alt["year_to"] is None
    assert alt["min_duration"] == 150
    assert alt["max_duration"] is None
    assert "tag_cuts" not in alt

    page = client.get("/admin/stations/alt").text
    assert 'name="year_min"' in page and 'value="2000.0"' in page
    assert "Station cuts" in page


def test_a_whole_library_station_can_be_saved(console):
    client, cfg, _ = console
    login(client)
    response = client.post("/admin/stations/alt", data={"name": "Alternative"})
    assert response.status_code == 200
    alt = {item["id"]: item for item in saved_stations(cfg)}["alt"]
    assert alt["include_artists"] == []
    assert alt["include_albums"] == []
    assert alt["include_tracks"] == []


def test_the_lineup_lists_round_trip(console):
    client, cfg, _ = console
    login(client)
    client.post(
        "/admin/stations/alt",
        data={"name": "Alternative",
              "include_artists": json.dumps(["Giraffe"]),
              "exclude_artists": json.dumps(["Porcupine Tree"]),
              "include_albums": json.dumps(["al-1"]),
              "exclude_albums": json.dumps(["al-2"]),
              "include_tracks": json.dumps(["t-1"]),
              "exclude_tracks": json.dumps(["t-2"])},
    )
    alt = {item["id"]: item for item in saved_stations(cfg)}["alt"]
    assert alt["include_artists"] == ["Giraffe"]
    assert alt["exclude_artists"] == ["Porcupine Tree"]
    assert alt["include_albums"] == ["al-1"]
    assert alt["exclude_albums"] == ["al-2"]
    assert alt["include_tracks"] == ["t-1"]
    assert alt["exclude_tracks"] == ["t-2"]


def test_unchecking_always_programming_is_saved(console):
    client, cfg, _ = console
    login(client)
    client.post("/admin/stations/alt", data={"name": "Alternative"})
    alt = {item["id"]: item for item in saved_stations(cfg)}["alt"]
    assert alt["always_pick"] is False


def test_deleting_a_station_removes_it_and_only_it(console):
    client, cfg, _ = console
    login(client)
    client.post("/admin/stations/alt/delete")
    ids = [item["id"] for item in saved_stations(cfg)]
    assert "alt" not in ids
    assert "all" in ids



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
    _write_pick(state, "alt", strategy="topk", penalties=["genre", "transition"],
                top=[{"id": "t1", "artist": "Artist", "title": "Title",
                      "score": 1.5}])
    page = client.get("/admin/queue?station=alt").text
    assert "?station=all" in page and "?station=alt" in page
    assert "2026-11-17" in page
    assert "selection: topk" in page
    assert "1.500" in page
    assert "What's next" in page
    assert "penalties: genre, transition" in page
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


def test_the_station_page_is_the_library_browser(console):
    client, _, _ = console
    login(client)
    _seed_artists(store.conn(), 2)

    page = client.get("/admin/stations/alt").text
    assert "station-library" in page
    assert 'name="view"' in page
    assert 'name="status"' in page
    assert 'value="included"' in page and 'value="excluded"' in page
    assert "data-multiselect" in page
    assert "Artist 001" in page and "Artist 002" in page
    assert "whole library" in page


def test_the_artist_view_searches_and_pages(console):
    client, _, _ = console
    login(client)
    _seed_artists(store.conn(), 75)

    match = client.post(
        "/admin/stations/alt/library",
        data={"view": "artists", "q": "artist 075"},
    ).text
    assert "Artist 075" in match
    assert "Artist 074" not in match
    assert 'data-clear-filter="q"' in match

    second = client.post(
        "/admin/stations/alt/library",
        data={"view": "artists", "page": "2"},
    ).text
    assert "page 2 of 2" in second
    assert "Artist 051" in second
    assert "Artist 001" not in second


def test_the_included_toggle_keeps_partly_playing_artists(console):
    client, _, _ = console
    login(client)
    conn = store.conn()
    insert_tracks(
        conn,
        [
            ("old", "http://navidrome/old", "Old", "Artist A", "Album A",
             "al-a", 1, 1999, "", 200, "Artist A", "artist a"),
            ("new", "http://navidrome/new", "New", "Artist A", "Album A",
             "al-a", 2, 2005, "", 200, "Artist A", "artist a"),
        ],
        columns=("id", "uri", "title", "artist", "album", "album_id",
                 "track_no", "year", "genre", "duration", "album_artist",
                 "album_artist_key"),
    )

    page = client.post(
        "/admin/stations/alt/library",
        data={"view": "artists", "status": "included",
              "year_min": "2000", "year_max": "2010"},
    ).text
    assert "Artist A" in page


def test_the_artist_view_groups_by_album_artist(console):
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

    page = client.post(
        "/admin/stations/alt/library", data={"view": "artists"}
    ).text
    assert "Artist 001" in page
    assert "Guest Credit" not in page


def test_a_row_action_edits_the_draft_but_not_the_saved_station(console):
    client, cfg, _ = console
    login(client)
    _seed_artists(store.conn(), 2)

    page = client.post(
        "/admin/stations/alt/library",
        data={"view": "artists", "action": "include",
              "kind": "artist", "key": "Artist 001"},
    ).text
    assert "Artist 001" in page
    assert "include_artists" in page
    assert "danger lineup-clear" in page
    assert "cannot be undone" in page
    # The hidden input carries the new draft, but the file is untouched.
    assert "Artist 001" in page
    alt = {item["id"]: item for item in saved_stations(cfg)}["alt"]
    assert alt.get("include_artists", []) == []


def test_the_oob_state_round_trips_into_the_save(console):
    client, cfg, _ = console
    login(client)
    _seed_artists(store.conn(), 2)

    fragment = client.post(
        "/admin/stations/alt/library",
        data={"view": "artists", "action": "include",
              "kind": "artist", "key": "Artist 002"},
    ).text
    match = re.search(r'name="include_artists" value=\'(.*?)\'', fragment, re.S)
    assert match, "the OOB state carries the hidden include list"
    draft = json.loads(match.group(1))
    assert draft == ["Artist 002"]

    client.post(
        "/admin/stations/alt",
        data={"name": "Alternative", "include_artists": json.dumps(draft)},
    )
    alt = {item["id"]: item for item in saved_stations(cfg)}["alt"]
    assert alt["include_artists"] == ["Artist 002"]


def test_a_lineup_that_matches_nothing_is_refused(console):
    client, cfg, _ = console
    login(client)
    _seed_artists(store.conn(), 2)
    before = saved_stations(cfg)
    response = client.post(
        "/admin/stations/alt",
        data={"name": "Alternative",
              "include_artists": json.dumps(["Nobody"])},
    )
    assert "Nothing would play" in response.text
    assert saved_stations(cfg) == before


def _seed_energy(conn, low=0.1, high=0.9):
    insert_tracks(
        conn,
        [
            ("low", "http://navidrome/low", "Low Energy", "Artist A", "Album A",
             "al-a", 1, 1999, "", 200, "Artist A", "artist a"),
            ("high", "http://navidrome/high", "High Energy", "Artist B", "Album B",
             "al-b", 1, 2005, "", 200, "Artist B", "artist b"),
            ("untagged", "http://navidrome/untagged", "No Tags", "Artist C", "Album C",
             "al-c", 1, 2010, "", 200, "Artist C", "artist c"),
        ],
        columns=("id", "uri", "title", "artist", "album", "album_id", "track_no",
                 "year", "genre", "duration", "album_artist", "album_artist_key"),
    )
    store_conn = features.connect(create=True)
    try:
        values = [0.0] * len(tag_store.TARGETS)
        values[tag_store.TARGET["energy"]] = low
        tag_queries.insert(store_conn, ("low", tag_store.VERSION, *values, 1))
        values = [0.0] * len(tag_store.TARGETS)
        values[tag_store.TARGET["energy"]] = high
        tag_queries.insert(store_conn, ("high", tag_store.VERSION, *values, 1))
    finally:
        store_conn.close()


def test_the_station_page_renders_the_tag_columns_and_ranges(console):
    client, _, _ = console
    login(client)
    _seed_energy(store.conn())

    page = client.get("/admin/stations/alt").text
    for label in ("Valence", "Energy", "Dance", "Instr.", "Acoustic", "Speech", "Loudness"):
        assert label in page, label
    assert "0.90" in page
    assert 'name="energy_min"' in page


def test_the_tag_filter_matches_tagged_rows_and_hides_untagged(console):
    client, _, _ = console
    login(client)
    _seed_energy(store.conn())

    page = client.post(
        "/admin/stations/alt/library",
        data={"view": "tracks", "energy_min": "0.8"},
    ).text
    assert "High Energy" in page
    assert "Low Energy" not in page
    assert "No Tags" not in page, "an active tag range hides untagged rows"
    assert 'data-clear-filter="energy"' in page


def test_the_year_filter_uses_a_range(console):
    client, _, _ = console
    login(client)
    _seed_energy(store.conn())

    page = client.post(
        "/admin/stations/alt/library",
        data={"view": "tracks", "year_min": "2000", "year_max": "2020"},
    ).text
    assert "High Energy" in page and "No Tags" in page
    assert "Low Energy" not in page
    assert 'data-clear-filter="year"' in page


def test_include_all_persists_the_whole_filtered_view(console):
    client, cfg, _ = console
    login(client)
    _seed_artists(store.conn(), 3)

    page = client.post(
        "/admin/stations/alt/library",
        data={"view": "artists", "action": "include_all"},
    ).text
    assert "Artist 001" in page and "Artist 002" in page and "Artist 003" in page
    # The draft is in the OOB hidden input, the file is still the whole library.
    alt = {item["id"]: item for item in saved_stations(cfg)}["alt"]
    assert alt.get("include_artists", []) == []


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
        "/admin/stations/alt",
        data={
            "name": "Alternative",
            "tagline": "Leftfield guitar music",
            "tags": "indie, post-punk",
            "language": "en",
            "country": "uy",
        },
    )

    alt = {item["id"]: item for item in saved_stations(cfg)}["alt"]
    assert alt["tagline"] == "Leftfield guitar music"
    assert alt["tags"] == ["indie", "post-punk"]
    assert alt["language"] == "en"
    assert alt["country"] == "UY"


def test_a_station_logo_is_uploaded_served_and_removed(console):
    client, cfg, _ = console
    login(client)
    image = b"\x89PNG\r\n\x1a\n" + b"0" * 24

    response = client.post(
        "/admin/stations/alt/logo",
        files={"logo": ("logo.png", image, "image/png")},
        data={"action": "upload"},
        follow_redirects=False,
    )

    assert response.status_code == 303
    alt = {item["id"]: item for item in saved_stations(cfg)}["alt"]
    assert alt["logo"].startswith("logos/")
    served = client.get("/logo/alt.png")
    assert served.status_code == 200
    assert served.content == image

    client.post(
        "/admin/stations/alt/logo",
        data={"action": "delete"},
        follow_redirects=False,
    )
    alt = {item["id"]: item for item in saved_stations(cfg)}["alt"]
    assert alt["logo"] == ""
    assert not any((cfg / "logos").glob("*.png"))


def test_a_station_logo_must_be_an_image(console):
    client, cfg, _ = console
    login(client)

    client.post(
        "/admin/stations/alt/logo",
        files={"logo": ("notes.txt", b"not an image", "text/plain")},
        data={"action": "upload"},
        follow_redirects=False,
    )

    alt = {item["id"]: item for item in saved_stations(cfg)}["alt"]
    assert alt.get("logo", "") == ""


def test_the_station_form_exposes_identity_and_listen_links(console):
    client, _, _ = console
    login(client)

    page = client.get("/admin/stations/alt").text

    assert 'name="tagline"' in page
    assert 'name="tags"' in page
    assert 'name="language"' in page
    assert 'name="country"' in page
    assert "/alt.pls" in page
    assert "All stations (M3U)" in page


def test_the_station_page_has_open_graph_and_a_station_favicon(console):
    client, _, _ = console
    page = client.get("/s/alt").text

    assert 'property="og:title"' in page
    assert 'property="og:url"' in page
    assert 'href="/logo/alt.png"' in page

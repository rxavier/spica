"""MusicBrainz genre caching: ask once, remember the answer, remember the misses.

The job used to store only answers, so forty artists whose lookup came back empty were
re-asked on every refresh — eight minutes of throttled requests per import, for ever.
These tests pin both halves of the fix: a miss is an answer worth caching, a failure to
ask is not, and the id Navidrome already carries is used instead of a name search.
"""

from __future__ import annotations

import json
import time

import pytest

from spica import config, enrich, navidrome, worker
from spica.worker_jobs.genres import _artists_without_mb_genres, _mb_pending
from tests.factories import insert_track, insert_tracks


def seed(conn, artists=("Loud Band", "Quiet Band")) -> None:
    rows = []
    for i, name in enumerate(artists):
        for j in range(2):
            track_id = f"{i}{j}" + "x" * 20
            rows.append((track_id, f"http://navidrome/{track_id}.flac", f"song {i}-{j}",
                         name, f"album {i}", f"al{i}", j + 1, 2000, "", 200,
                         name, navidrome.name_key(name)))
    with conn:
        insert_tracks(conn, rows)


@pytest.fixture
def conn(station, tmp_path):
    db = navidrome.connect(tmp_path / "index.db")
    seed(db)
    yield db
    db.close()


def answer(artist, albums=None, mbid=None):
    return {"mbid": mbid or "id-" + artist, "name": artist,
            "genres": [{"name": "Progressive Rock", "votes": 3}]}


def test_a_partial_musicbrainz_failure_keeps_the_slice_going(conn, monkeypatch):
    def flaky(artist, albums=None, mbid=None):
        return answer(artist, albums, mbid) if artist == "Loud Band" else None

    monkeypatch.setattr(enrich, "mb_artist_genres", flaky)
    result = worker.run_musicbrainz(conn, 1, log=lambda *a: None)

    assert result["artists"] == 2
    assert result["failed"] == 1
    assert result["remaining"] == 1, "the unanswered artist is retried"
    assert result["inferred"] == 0, "inference waits for the provider pass"


def test_a_musicbrainz_slice_leaves_the_rest_for_the_next_job(conn, monkeypatch):
    monkeypatch.setattr(config, "MB_SLICE", 1)
    monkeypatch.setattr(enrich, "mb_artist_genres", answer)

    result = worker.run_musicbrainz(conn, 1, log=lambda *a: None)

    assert result["artists"] == 1
    assert result["remaining"] == 1
    assert result["inferred"] == 0, "inference waits for the provider pass"
    assert worker.missing_musicbrainz(conn) == 1


def test_a_miss_is_cached_and_not_asked_again(conn, monkeypatch):
    asked: list[str] = []

    def empty(artist, albums=None, mbid=None):
        asked.append(artist)
        return {"mbid": "", "name": artist, "genres": []}

    monkeypatch.setattr(enrich, "mb_artist_genres", empty)
    result = worker.run_musicbrainz(conn, 1, log=lambda *a: None)

    assert result["artists"] == 2 and result["found"] == 0
    assert worker.missing_musicbrainz(conn) == 0
    assert worker.run_musicbrainz(conn, 1, log=lambda *a: None)["artists"] == 0
    assert len(asked) == 2, "the second run must not ask again"


def test_a_failed_ask_is_not_cached(conn, monkeypatch):
    """`None` is "could not ask", not "nothing there": the next run has to try again."""
    monkeypatch.setattr(enrich, "mb_artist_genres",
                        lambda artist, albums=None, mbid=None: None)
    result = worker.run_musicbrainz(conn, 1, log=lambda *a: None)
    assert result["failed"] == 2 and result["remaining"] == 2
    assert worker.missing_musicbrainz(conn) == 2
    stored = conn.execute("SELECT COUNT(*) FROM mb_artist_genres").fetchone()[0]
    assert stored == 0


def test_an_answer_with_genres_is_cached_with_them(conn, monkeypatch):
    monkeypatch.setattr(enrich, "mb_artist_genres", answer)
    result = worker.run_musicbrainz(conn, 1, log=lambda *a: None)
    assert result["found"] == 2
    row = conn.execute("SELECT genres, mbid FROM mb_artist_genres WHERE artist_key = ?",
                       ("loud band",)).fetchone()
    assert "Progressive Rock" in row["genres"] and row["mbid"] == "id-Loud Band"


def test_a_stale_miss_is_asked_again(conn):
    with conn:
        conn.execute(
            "INSERT INTO mb_artist_genres (artist_key, mbid, genres, fetched_at)"
            " VALUES (?,?,?,?)",
            ("loud band", "", "[]", int(time.time()) - config.MB_GENRES_TTL_S - 60),
        )
        conn.execute(
            "INSERT INTO mb_artist_genres (artist_key, mbid, genres, fetched_at)"
            " VALUES (?,?,?,?)",
            ("quiet band", "", "[]", int(time.time())),
        )
    missing = [row["artist"] for row in _artists_without_mb_genres(conn)]
    assert missing == ["Loud Band"]


def test_the_navidrome_id_is_used_instead_of_a_name_search(conn, monkeypatch):
    with conn:
        conn.execute(
            "INSERT OR REPLACE INTO artist_mbids (name, mbid, source, fetched_at)"
            " VALUES (?,?,?,?)", ("Loud Band", "0f1e2d3c", "navidrome", int(time.time())),
        )
    seen: dict[str, str | None] = {}

    def capture(artist, albums=None, mbid=None):
        seen[artist] = mbid
        return {"mbid": mbid or "", "name": artist, "genres": []}

    monkeypatch.setattr(enrich, "mb_artist_genres", capture)
    worker.run_musicbrainz(conn, 1, log=lambda *a: None)
    assert seen["Loud Band"] == "0f1e2d3c"
    assert seen["Quiet Band"] is None


def test_a_known_id_skips_the_name_search(monkeypatch):
    urls: list[str] = []

    def fake_get(url, attempts=3):
        urls.append(url)
        if "/artist/abc?" in url:
            return {"genres": [{"name": "indie rock", "count": 4}]}
        raise AssertionError(f"name search on a known id: {url}")

    monkeypatch.setattr(enrich, "_mb_get", fake_get)
    monkeypatch.setattr(enrich, "_artist_overrides", lambda: {})
    info = enrich.mb_artist_genres("Some Name", mbid="abc", pause=0)
    assert info["genres"] == [{"name": "indie rock", "votes": 4}]
    assert len(urls) == 1 and "/artist/abc?" in urls[0]


def test_a_name_with_no_hits_is_an_empty_answer_not_a_failure(monkeypatch):
    monkeypatch.setattr(enrich, "_mb_get", lambda url, attempts=3: {"artists": []})
    monkeypatch.setattr(enrich, "_artist_overrides", lambda: {})
    info = enrich.mb_artist_genres("Nobody At All", pause=0)
    assert info == {"mbid": "", "name": "Nobody At All", "genres": []}


def test_a_service_that_cannot_be_reached_is_a_failure(monkeypatch):
    def boom(url, attempts=3):
        raise TimeoutError("musicbrainz is down")

    monkeypatch.setattr(enrich, "_mb_get", boom)
    monkeypatch.setattr(enrich, "_artist_overrides", lambda: {})
    assert enrich.mb_artist_genres("Some Name", pause=0) is None


def test_operator_pins_use_the_same_fold_as_the_lookup(tmp_path, monkeypatch):
    """A pin for 'Frost*' or 'AC/DC' has to survive the punctuation in the name."""
    import json

    from spica import genres

    monkeypatch.setattr(config, "CONFIG_DIR", tmp_path)
    (tmp_path / "artist-mbids.json").write_text(
        json.dumps({"Frost*": "frost-id", "AC/DC": "acdc-id"}), encoding="utf-8"
    )

    pins = enrich._artist_overrides()

    assert pins[genres.fold("Frost*")] == "frost-id"
    assert pins[genres.fold("AC/DC")] == "acdc-id"
    assert pins.get(genres.fold("frost*")) == "frost-id"


def _release_tracks(conn):
    for track_id, title in (("r-one" + "x" * 17, "one"), ("r-two" + "x" * 17, "two")):
        insert_track(
            conn, id=track_id, uri=f"http://navidrome/{track_id}.flac",
            title=title, artist="Loud Band", album="Record", album_id="al9",
            album_artist="Loud Band", mbz_album="rel-1", duration=200,
        )
    return ["r-one" + "x" * 17, "r-two" + "x" * 17]


def test_a_provider_outage_fails_the_slice(conn, monkeypatch):
    seed(conn, artists=tuple(f"Band {i}" for i in range(12)))
    monkeypatch.setattr(enrich, "mb_artist_genres",
                        lambda artist, albums=None, mbid=None: None)

    with pytest.raises(RuntimeError):
        worker.run_musicbrainz(conn, 1, log=lambda *a: None)


def test_a_fresh_cached_release_still_needs_its_untagged_tracks(conn):
    _release_tracks(conn)
    with conn:
        conn.execute(
            "INSERT INTO mb_release_genres (release_id, genres, fetched_at)"
            " VALUES (?,?,?)",
            ("rel-1", json.dumps([{"name": "Rock", "votes": 3}]), int(time.time())),
        )

    assert _mb_pending(conn) == 3, "two artists and the release to re-apply"


def test_a_release_group_fills_an_artist_with_no_genres(conn, monkeypatch):
    ids = _release_tracks(conn)
    monkeypatch.setattr(enrich, "mb_artist_genres",
                        lambda artist, albums=None, mbid=None:
                        {"mbid": "", "name": artist, "genres": []})
    asked: list[str] = []

    def release(rid):
        asked.append(rid)
        return [{"name": "Rock", "votes": 3}]

    monkeypatch.setattr(enrich, "mb_release_genres", release)

    result = worker.run_musicbrainz(conn, 1, log=lambda *a: None)

    assert result["release_found"] == 1 and result["tracks_from_release"] == 2
    rows = conn.execute(
        "SELECT label, source FROM track_genres WHERE track_id = ?", (ids[0],)
    ).fetchall()
    assert ("Rock", "release-group") in {(row["label"], row["source"]) for row in rows}
    worker.run_musicbrainz(conn, 1, log=lambda *a: None)
    assert asked == ["rel-1"], "a cached release answer is not asked again"


def test_a_release_miss_is_cached_and_not_asked_again(conn, monkeypatch):
    _release_tracks(conn)
    monkeypatch.setattr(enrich, "mb_artist_genres",
                        lambda artist, albums=None, mbid=None:
                        {"mbid": "", "name": artist, "genres": []})
    asked: list[str] = []

    monkeypatch.setattr(enrich, "mb_release_genres",
                        lambda rid: asked.append(rid) or [])

    result = worker.run_musicbrainz(conn, 1, log=lambda *a: None)
    assert result["release_found"] == 0
    assert worker.missing_musicbrainz(conn) == 1, "the tracks are still untagged"
    worker.run_musicbrainz(conn, 1, log=lambda *a: None)
    assert asked == ["rel-1"], "the miss is cached; only re-applied"


def test_a_failed_release_lookup_is_not_cached(conn, monkeypatch):
    _release_tracks(conn)
    monkeypatch.setattr(enrich, "mb_artist_genres",
                        lambda artist, albums=None, mbid=None:
                        {"mbid": "", "name": artist, "genres": []})
    asked: list[str] = []

    monkeypatch.setattr(enrich, "mb_release_genres",
                        lambda rid: asked.append(rid) or None)

    result = worker.run_musicbrainz(conn, 1, log=lambda *a: None)
    assert result["failed"] == 1 and result["remaining"] == 1
    assert worker.missing_musicbrainz(conn) == 1

    result = worker.run_musicbrainz(conn, 1, log=lambda *a: None)
    assert result["failed"] == 1 and result["remaining"] == 1
    assert asked == ["rel-1", "rel-1"], "a failed request is retried, not remembered"


def test_untagged_tracks_take_the_artist_dominant_label(conn, monkeypatch):
    ids = []
    for i in range(3):
        track_id = f"solo{i}" + "x" * 17
        insert_track(
            conn, id=track_id, uri=f"http://navidrome/{track_id}.flac",
            title=f"solo {i}", artist="Solo", album="Record", album_id="al8",
            album_artist="Solo", duration=200,
        )
        ids.append(track_id)
    with conn:
        conn.executemany(
            "INSERT OR IGNORE INTO track_genres (track_id, label, source) VALUES (?,?,?)",
            [(ids[0], "Rock", "tag"), (ids[1], "Rock", "tag")],
        )
    monkeypatch.setattr(enrich, "mb_artist_genres",
                        lambda artist, albums=None, mbid=None:
                        {"mbid": "", "name": artist, "genres": []})
    monkeypatch.setattr(enrich, "mb_release_genres", lambda rid: [])

    result = worker.run_musicbrainz(conn, 1, log=lambda *a: None)

    assert result["inferred"] >= 1
    row = conn.execute(
        "SELECT label, source FROM track_genres WHERE track_id = ?", (ids[2],)
    ).fetchone()
    assert (row["label"], row["source"]) == ("Rock", "inferred")


def test_a_cached_release_answer_is_reapplied_without_asking(conn, monkeypatch):
    ids = _release_tracks(conn)
    monkeypatch.setattr(enrich, "mb_artist_genres",
                        lambda artist, albums=None, mbid=None:
                        {"mbid": "", "name": artist, "genres": []})
    asked: list[str] = []
    monkeypatch.setattr(enrich, "mb_release_genres",
                        lambda rid: asked.append(rid) or [{"name": "Rock", "votes": 3}])
    worker.run_musicbrainz(conn, 1, log=lambda *a: None)
    assert asked == ["rel-1"]

    with conn:
        conn.execute("DELETE FROM track_genres")
    asked.clear()

    worker.run_musicbrainz(conn, 1, log=lambda *a: None)

    assert asked == [], "a cached answer is applied, not requested again"
    rows = {(row["label"], row["source"]) for row in conn.execute(
        "SELECT label, source FROM track_genres WHERE track_id = ?", (ids[0],))}
    assert ("Rock", "release-group") in rows

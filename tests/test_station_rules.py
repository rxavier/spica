"""A station line-up: the whole-library sentinel, specificity and usable tracks.

The station is explicit now. No include anywhere means everything; one include
anywhere means only included tracks. Excludes subtract, and the most specific rule
wins: track > album > artist. A four-second gap between songs is still not music.
"""

from __future__ import annotations

import pytest

from spica import config, navidrome, rules
from tests.factories import insert_tracks


def track(track_id: str, artist: str, *, album: str = "Record",
          album_id: str = "", duration: int = 200,
          album_artist: str | None = None) -> tuple:
    record_artist = album_artist if album_artist is not None else artist
    return (
        track_id,
        f"http://navidrome/{track_id}.flac",
        f"title {track_id}",
        artist,
        album,
        album_id or f"al-{track_id}",
        1,
        2000,
        "",
        duration,
        record_artist,
        navidrome.name_key(record_artist),
    )


@pytest.fixture
def db(station, tmp_path):
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        insert_tracks(conn, [
            track("g" * 22, "Giraffe", album="Record", album_id="al-g"),
            track("p" * 22, "Porcupine Tree", album="Other", album_id="al-p"),
            track("c" * 22, "Clash", album="Third", album_id="al-c", duration=150),
            track("s" * 22, "Silence", album="Gaps", album_id="al-s", duration=4),
            track("z" * 22, "Unknown Length", album="Long", album_id="al-z", duration=0),
        ])
    yield conn
    conn.close()


def ids(conn, station) -> set[str]:
    return {row["id"] for row in rules.rows_for_station(conn, station)}


def test_no_includes_means_the_whole_library(db):
    got = ids(db, config.Station(id="all", name="Everything"))
    assert got == {"g" * 22, "p" * 22, "c" * 22, "z" * 22}
    assert "s" * 22 not in got, "four seconds of silence is not a track"


def test_an_artist_include_narrows_to_that_artist(db):
    station = config.Station(id="alt", name="Alt", include_artists=("Giraffe",))
    assert ids(db, station) == {"g" * 22}


def test_an_album_include_narrows_to_that_album(db):
    station = config.Station(id="alt", name="Alt", include_albums=("al-p",))
    assert ids(db, station) == {"p" * 22}


def test_a_track_include_narrows_to_that_track(db):
    station = config.Station(id="alt", name="Alt", include_tracks=("c" * 22,))
    assert ids(db, station) == {"c" * 22}


def test_an_album_exclude_beats_an_artist_include(db):
    station = config.Station(
        id="alt", name="Alt",
        include_artists=("Giraffe",), exclude_albums=("al-g",),
    )
    assert "g" * 22 not in ids(db, station)


def test_a_track_include_beats_an_album_exclude(db):
    station = config.Station(
        id="alt", name="Alt",
        include_tracks=("g" * 22,), exclude_albums=("al-g",),
    )
    assert "g" * 22 in ids(db, station)


def test_an_album_include_beats_an_artist_exclude(db):
    station = config.Station(
        id="alt", name="Alt",
        include_albums=("al-g",), exclude_artists=("Giraffe",),
    )
    assert "g" * 22 in ids(db, station)


def test_a_track_exclude_beats_an_artist_include(db):
    station = config.Station(
        id="alt", name="Alt",
        include_artists=("Giraffe",), exclude_tracks=("g" * 22,),
    )
    assert "g" * 22 not in ids(db, station)


def test_an_artist_rule_uses_the_album_artist(db):
    with db:
        insert_tracks(db, [
            track("v" * 22, "Guest Credit", album="Record", album_id="al-g",
                  album_artist="Giraffe"),
        ])
    by_guest = config.Station(id="alt", name="Alt", include_artists=("Guest Credit",))
    assert "v" * 22 not in ids(db, by_guest)
    by_record = config.Station(id="alt", name="Alt", include_artists=("Giraffe",))
    assert {"g" * 22, "v" * 22} <= ids(db, by_record)


def test_a_non_empty_include_that_matches_nothing_does_not_fall_back(db):
    station = config.Station(id="alt", name="Alt", include_artists=("Nobody",))
    assert ids(db, station) == set()


def test_the_floor_beats_an_explicit_include(db):
    station = config.Station(id="alt", name="Alt", include_tracks=("s" * 22,))
    assert "s" * 22 not in ids(db, station)


def test_an_unknown_duration_is_not_a_veto(db):
    station = config.Station(id="alt", name="Alt", include_tracks=("z" * 22,))
    assert ids(db, station) == {"z" * 22}


def test_the_floor_can_be_turned_off(db, monkeypatch):
    monkeypatch.setattr(config, "MIN_TRACK_S", 0)
    station = config.Station(id="alt", name="Alt", include_tracks=("s" * 22,))
    assert ids(db, station) == {"s" * 22}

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
          album_id: str = "", duration: int = 200, year: int = 2000,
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
        year,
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


def test_a_duration_cut_drops_an_included_track(db):
    cut = config.Station(id="alt", name="Alt", include_artists=("Giraffe",),
                         min_duration=250)
    assert ids(db, cut) == set()

    unknown = config.Station(id="alt", name="Alt", include_tracks=("z" * 22,),
                             min_duration=250)
    assert ids(db, unknown) == {"z" * 22}, "no duration is no data, not a veto"


def test_a_year_cut_drops_an_included_track(db):
    with db:
        insert_tracks(db, [track("y" * 22, "Unknown Year", year=0,
                                 album_id="al-y")])
    old = config.Station(id="alt", name="Alt", include_artists=("Giraffe",),
                         year_from=2010)
    assert ids(db, old) == set()

    unknown = config.Station(id="alt", name="Alt", include_tracks=("y" * 22,),
                             year_from=2010)
    assert ids(db, unknown) == {"y" * 22}, "an unknown year is not a veto"


def test_an_explicit_include_still_obeys_the_duration_cut(db):
    station = config.Station(id="alt", name="Alt", include_tracks=("g" * 22,),
                             max_duration=150)
    assert ids(db, station) == set()


def test_the_instrumental_cut_drops_tagged_rows_and_passes_unknown(db):
    from spica import features
    from spica import tags as tag_store
    from spica.queries import tags as tag_queries

    store = features.connect(create=True)
    try:
        for track_id, value in (("g" * 22, 0.9), ("c" * 22, 0.1)):
            values = [0.0] * len(tag_store.TARGETS)
            values[tag_store.TARGET["instrumentalness"]] = value
            tag_queries.insert(store, (track_id, tag_store.VERSION, *values, 1))
    finally:
        store.close()

    station = config.Station(
        id="alt", name="Alt",
        include_tracks=("g" * 22, "c" * 22, "z" * 22),
        exclude_instrumental=True,
    )
    assert ids(db, station) == {"c" * 22, "z" * 22}


def test_the_popularity_cut_uses_the_artist_percentile(db):
    from spica.queries import enrichment

    rows = []
    tracks = []
    for i, plays in enumerate((0, 100, 200, 300, 400)):
        track_id = f"pop-{i}"
        tracks.append(track(track_id, "Popular", album=f"Album {i}",
                            album_id=f"al-pop-{i}"))
        rows.append((track_id, plays, 1, "listenbrainz", 1))
    with db:
        insert_tracks(db, tracks)
        enrichment.replace_popularity(db, rows)

    station = config.Station(id="alt", name="Alt", include_artists=("Popular",),
                             min_popularity=50)
    assert ids(db, station) == {"pop-2", "pop-3", "pop-4"}

"""Relative popularity: percentiles inside the artist, guards, and the band."""

from __future__ import annotations

import pytest

from spica import config, navidrome, popularity, rules
from spica.queries import enrichment
from tests.factories import insert_track


def _seed(conn, artist, plays, *, album_artist=None, prefix=None):
    """Tracks for one artist with the given ListenBrainz play counts."""
    prefix = prefix or artist.replace(" ", "-").lower()
    rows = []
    for i, playcount in enumerate(plays):
        track_id = f"{prefix}{i}"
        insert_track(
            conn, id=track_id, uri=f"http://navidrome/{track_id}.flac",
            title=f"{artist} {i}", artist=artist,
            album_artist=album_artist or artist, album="Record",
        )
        rows.append((track_id, playcount, 1, "listenbrainz", 1))
    with conn:
        enrichment.replace_popularity(conn, rows)
    return [row[0] for row in rows]


@pytest.fixture()
def conn(station, tmp_path):
    conn = navidrome.connect(tmp_path / "index.db")
    yield conn
    conn.close()


def test_the_percentile_is_inside_the_artist(conn):
    ids = _seed(conn, "Band", [0, 100, 200, 300, 400])
    rank = popularity.profiles(conn)
    assert [round(rank[track_id], 1) for track_id in ids] == [0.0, 25.0, 50.0, 75.0, 100.0]


def test_tied_plays_share_the_average_position(conn):
    ids = _seed(conn, "Band", [0, 0, 100, 200, 300, 400])
    rank = popularity.profiles(conn)
    assert rank[ids[0]] == rank[ids[1]] == pytest.approx(100 * 0.5 / 5)


def test_too_few_figures_is_ignored(conn):
    ids = _seed(conn, "Band", [0, 100, 200, 300])
    assert popularity.profiles(conn) == {}
    assert popularity.filter_rows(
        conn, [{"id": track_id} for track_id in ids],
        config.Station(id="x", name="X", min_popularity=90)) == [
        {"id": track_id} for track_id in ids]


def test_a_low_ceiling_is_ignored(conn):
    _seed(conn, "Band", [0, 10, 20, 30, 99])
    assert popularity.profiles(conn) == {}


def test_a_pile_of_zeros_is_ignored(conn):
    _seed(conn, "Band", [0, 0, 0, 10, 20])
    assert popularity.profiles(conn) == {}


def test_other_sources_are_not_popularity(conn):
    ids = _seed(conn, "Band", [0, 100, 200, 300, 400])
    insert_track(conn, id="lfm-only", uri="http://navidrome/lfm.flac",
                 title="Other source only", artist="Band", album_artist="Band")
    with conn:
        enrichment.replace_popularity(
            conn, [("lfm-only", 999_999, 999_999, "other", 2)])
    rank = popularity.profiles(conn)
    assert rank[ids[4]] == 100.0
    assert rank[ids[0]] == 0.0
    assert "lfm-only" not in rank, "another source is not a popularity source"


def test_the_band_keeps_the_ranked_rows_and_lets_guarded_artists_through(conn):
    ranked = _seed(conn, "Ranked", [0, 100, 200, 300, 400])
    guarded = _seed(conn, "Guarded", [0, 0, 0, 5, 9])
    rows = [{"id": track_id} for track_id in ranked + guarded]
    station = config.Station(id="x", name="X", min_popularity=50, max_popularity=100)

    kept = {row["id"] for row in popularity.filter_rows(conn, rows, station)}

    assert kept == {ranked[2], ranked[3], ranked[4], *guarded}


def test_a_band_that_matches_nothing_is_ignored(conn):
    ids = _seed(conn, "Band", [0, 100, 200, 300, 400])
    rows = [{"id": track_id} for track_id in ids]
    station = config.Station(id="x", name="X", min_popularity=90, max_popularity=90)
    assert popularity.filter_rows(conn, rows, station) == rows


def test_the_station_match_applies_the_band(conn, monkeypatch):
    ranked = _seed(conn, "Ranked", [0, 100, 200, 300, 400])
    station = config.Station(id="x", name="X", min_popularity=90)
    rows = rules.rows_for_station(conn, station)
    assert {row["id"] for row in rows} == {ranked[4]}

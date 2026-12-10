"""The rotation is a list, but it still has to respect what just played.

The pool is written from a fresh shuffle at rebuild time. These pin the two things
that keep it from opening on the last record: recent tracks are left out of the
list, and the first placement is seeded with the artists and album that just aired.
"""

from __future__ import annotations

from spica import config, navidrome, pool, queue, subsonic
from spica.picker import shape
from spica.queries import features as feature_queries
from tests.factories import insert_track, insert_tracks


def _track(track_id: str, artist: str, album: str, album_id: str) -> tuple:
    return (
        track_id,
        f"http://navidrome/rest/stream?id={track_id}",
        f"title {track_id}",
        artist,
        album,
        album_id,
    )


def test_the_pool_leaves_out_recent_tracks_and_seeds_the_artist_window(
    tmp_path, monkeypatch, station,
):
    monkeypatch.setattr(config, "STATE_DIR", tmp_path)
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        insert_tracks(
            conn,
            [
                _track("a1", "Band A", "First", "al1"),
                _track("a2", "Band A", "First", "al1"),
                _track("a3", "Band A", "Second", "al2"),
                _track("b1", "Band B", "Other", "al3"),
                _track("b2", "Band B", "Other", "al3"),
                _track("c1", "Band C", "Third", "al4"),
                _track("c2", "Band C", "Third", "al4"),
                _track("d1", "Band D", "Fourth", "al5"),
            ],
            columns=("id", "uri", "title", "artist", "album", "album_id"),
        )
    # A1 and A2 just aired; Band A is the artist that must not open the rotation.
    queue.record(station, "a1", "title a1", "Band A", "fallback_rotation")
    queue.record(station, "a2", "title a2", "Band A", "fallback_rotation")

    pool.write_pools(conn, [station], log=lambda *args, **kwargs: None)
    lines = station.pool_file.read_text(encoding="utf-8").splitlines()
    ids = [subsonic.song_id(line) for line in lines]

    assert "a1" not in ids and "a2" not in ids, "recent tracks stay out of the rotation"
    assert len(ids) == 6
    first = conn.execute("SELECT * FROM tracks WHERE id = ?", (ids[0],)).fetchone()
    assert (first["album_artist"] or first["artist"]) != "Band A", (
        "the first placement is seeded with the artist that just aired"
    )


def test_a_tiny_station_keeps_a_rotation_even_when_everything_is_recent(
    tmp_path, monkeypatch, station,
):
    monkeypatch.setattr(config, "STATE_DIR", tmp_path)
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        track_id, uri, title, artist, album, album_id = _track(
            "only", "Only Band", "Only", "only"
        )
        insert_track(
            conn, id=track_id, uri=uri, title=title, artist=artist,
            album=album, album_id=album_id,
        )
    queue.record(station, "only", "title only", "Only Band", "fallback_rotation")

    pool.write_pools(conn, [station], log=lambda *args, **kwargs: None)
    assert station.pool_file.read_text(encoding="utf-8").strip()


def test_the_feature_store_is_read_once_for_all_stations(tmp_path, monkeypatch, station):
    """Replay gain is global, not per station: one read for the whole pool write."""
    from spica import features

    monkeypatch.setattr(config, "STATE_DIR", tmp_path)
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        insert_tracks(
            conn,
            [_track("a1", "Band A", "First", "al1"), _track("b1", "Band B", "Other", "al2")],
            columns=("id", "uri", "title", "artist", "album", "album_id"),
        )
    features.connect(tmp_path / "analysis.db", create=True).close()
    other = config.Station(id="other", name="Other")

    calls: list[int] = []
    real = feature_queries.replay_gains
    monkeypatch.setattr(feature_queries, "replay_gains",
                        lambda c: calls.append(1) or real(c))

    pool.write_pools(conn, [station, other], log=lambda *args, **kwargs: None)

    assert len(calls) == 1


def test_a_fresh_pool_starts_after_the_track_on_air(tmp_path, monkeypatch, station):
    monkeypatch.setattr(config, "STATE_DIR", tmp_path)
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        insert_tracks(
            conn,
            [_track("a1", "Band A", "First", "al1"),
             _track("b1", "Band B", "Other", "al2"),
             _track("c1", "Band C", "Third", "al3")],
            columns=("id", "uri", "title", "artist", "album", "album_id"),
        )
    monkeypatch.setattr(pool.mixer, "now_tail", lambda st: "Band B - title b1")

    pool.write_pools(conn, [station], log=lambda *a, **k: None)
    ids = [subsonic.song_id(line) for line in
           station.pool_file.read_text(encoding="utf-8").splitlines()]

    assert ids[0] != "b1", "the track on air is not the head a reload starts from"


def test_a_pool_rewrite_does_not_replay_the_track_on_air(tmp_path, monkeypatch, station):
    """The on-air track is the newest play, so the avoid window removes it."""
    monkeypatch.setattr(config, "STATE_DIR", tmp_path)
    conn = navidrome.connect(tmp_path / "index.db")
    with conn:
        insert_tracks(
            conn,
            [_track("a1", "Band A", "First", "al1"),
             _track("b1", "Band B", "Other", "al2"),
             _track("c1", "Band C", "Third", "al3")],
            columns=("id", "uri", "title", "artist", "album", "album_id"),
        )
    queue.record(station, "b1", "title b1", "Band B", "picker")
    monkeypatch.setattr(pool.mixer, "now_tail", lambda st: "Band B - title b1")

    pool.write_pools(conn, [station], log=lambda *a, **k: None)
    ids = [subsonic.song_id(line) for line in
           station.pool_file.read_text(encoding="utf-8").splitlines()]

    assert "b1" not in ids, "the track on air is not in the pool a reload reads"


def _reference_order(station, rows, salt, seed_artists=None, seed_album=""):
    """The original linear scan, kept here as the behavioural reference."""
    scored = sorted(rows, key=lambda row: pool._score(station, row, salt))
    out = []
    artist_window = shape.of(rows).artist_window
    recent_artists = list(seed_artists or [])[-artist_window:]
    recent_albums = [seed_album] if seed_album else []
    remaining = list(scored)
    while remaining:
        for i, row in enumerate(remaining):
            if row["album_id"] in recent_albums[-1:]:
                continue
            who = row["album_artist"] or row["artist"]
            if who in recent_artists[-artist_window:]:
                continue
            out.append(row)
            recent_artists.append(who)
            recent_albums.append(row["album_id"])
            remaining.pop(i)
            break
        else:
            row = remaining.pop(0)
            out.append(row)
            recent_artists.append(row["album_artist"] or row["artist"])
            recent_albums.append(row["album_id"])
    return [row["id"] for row in out]


def test_the_heap_order_matches_the_linear_reference(station):
    rows = [
        {"id": f"t{i}", "artist": f"A{i // 2}", "album_artist": f"A{i // 2}",
         "album_id": f"al{i // 2}"}
        for i in range(30)
    ]
    for salt in range(5):
        assert [row["id"] for row in pool.order(station, rows, salt=salt)] == \
            _reference_order(station, rows, salt)

    seeded = [row["id"] for row in pool.order(
        station, rows, salt=1, seed_artists=["A3", "A4"], seed_album="al7")]
    assert seeded == _reference_order(station, rows, 1, ["A3", "A4"], "al7")

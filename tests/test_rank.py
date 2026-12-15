"""The pick pipeline: E minus X, the context, the fallback and the two choices."""

from __future__ import annotations

import json
import random

import numpy as np
import pytest

from spica import config, features, mixer, navidrome, tags as tag_store
from spica.picker import memory, penalties, rank, year_escape
from spica.picker.library import Library
from tests.factories import insert_track

D = 8


class FakeRanker:
    """Scores candidates by their row order: 0, 1, 2, ..."""

    config = {"lowlevel_columns": []}

    def score(self, context, candidates, chunk=8192):
        return np.arange(len(candidates), dtype=np.float32)


class FirstComponentRanker:
    """Scores by the id index stored in the fixture embedding's first component.

    Unlike FakeRanker this does not depend on the order the station query returns,
    so a test that needs "t44 is the raw top" says exactly that.
    """

    config = {"lowlevel_columns": []}

    def score(self, context, candidates, chunk=8192):
        return candidates[:, 0].astype(np.float32)


def _embeddings(track_ids):
    rows = {track_id: i for i, track_id in enumerate(track_ids)}
    vectors = np.stack([np.full(D, i, np.float16) for i in range(len(track_ids))])
    return features.Embeddings(ids=tuple(track_ids), rows=rows, vectors=vectors)


def _index(tmp_path, count=45, **overrides):
    conn = navidrome.connect(tmp_path / "index.db")
    for i in range(count):
        fields = dict(
            id=f"t{i:02d}", uri=f"http://navidrome/{i}", title=f"Track {i}",
            artist=f"A{i:02d}", album_artist=f"A{i:02d}", album=f"Album {i}",
            album_id=f"al{i:02d}", track_no=1, year=2000, genre="Rock",
            duration=200, fetched_at=1000 - i,
        )
        fields.update(overrides.get(i, {}))
        insert_track(conn, **fields)
    return conn


def _history(station, track_ids):
    path = station.history_file
    path.parent.mkdir(parents=True, exist_ok=True)
    rows = [
        {"t": f"2026-01-01T00:{i:02d}:00Z", "id": track_id,
         "title": f"Played {i}", "artist": f"Played {i}", "source": "dj"}
        for i, track_id in enumerate(track_ids)
    ]
    path.write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")


@pytest.fixture()
def lib(tmp_path, monkeypatch, station):
    monkeypatch.setattr(config, "ANALYSIS", True)
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    conn = _index(tmp_path)
    return Library(conn)


def test_candidates_drop_the_track_window_on_air_and_queued(
        lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: ["t44"])
    _history(station, [f"t{i:02d}" for i in range(40)])
    got = {row["id"] for row in rank.candidates(lib, station)}
    assert got == {f"t{i:02d}" for i in range(40, 44)}


def test_the_artist_window_blocks_another_track_by_a_recent_artist(
        lib, station, monkeypatch):
    # t39 is the on-air track and by "Same"; t40..t44 are also "Same". The guard
    # is the current artist plus the last 11 picked artists.
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    conn = lib.conn
    with conn:
        for i in range(40, 44):
            conn.execute("UPDATE tracks SET album_artist = 'Same', artist = 'Same'"
                         " WHERE id = ?", (f"t{i:02d}",))
        conn.execute("UPDATE tracks SET album_artist = 'Same', artist = 'Same'"
                     " WHERE id = 't39'")
    _history(station, [f"t{i:02d}" for i in range(40)])
    got = {row["id"] for row in rank.candidates(lib, station)}
    assert got == {"t44"}, got


def test_the_album_of_the_track_on_air_is_out(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    conn = lib.conn
    with conn:
        conn.execute("UPDATE tracks SET album_id = 'shared' WHERE id IN"
                     " ('t39', 't40', 't41', 't42')")
    _history(station, [f"t{i:02d}" for i in range(40)])
    got = {row["id"] for row in rank.candidates(lib, station)}
    assert not {"t40", "t41", "t42"} & got


def test_top_k_keeps_one_track_per_artist_and_album():
    scores = np.array([5.0, 4.9, 4.8, 4.7, 4.6], dtype=np.float32)
    rows = [
        {"artist": "A", "album_artist": "A", "album_id": "x"},
        {"artist": "A", "album_artist": "A", "album_id": "x"},
        {"artist": "A", "album_artist": "A", "album_id": "y"},
        {"artist": "B", "album_artist": "B", "album_id": "z"},
        {"artist": "C", "album_artist": "C", "album_id": "z"},
    ]
    wide = config.Station(id="x", name="X", pick_k=3)
    got = [int(i) for i in rank.top_candidates(scores, wide, rows=rows)]
    # A's best and B, then the third seat comes from the best leftover score
    # (A's next album) because every other candidate repeats an artist or album.
    assert got == [0, 1, 3]


def test_the_diverse_pool_fills_back_up_when_players_run_out():
    scores = np.array([5.0, 4.0, 3.0, 2.0], dtype=np.float32)
    rows = [{"artist": "A", "album_artist": "A", "album_id": "x"}] * 4
    wide = config.Station(id="x", name="X", pick_k=3)
    got = [int(i) for i in rank.top_candidates(scores, wide, rows=rows)]
    assert got == [0, 1, 2]


class _FirstSeat:
    def choices(self, population, weights):
        return [population[0]]


class _SecondSeat:
    """A stand-in RNG that always takes the second candidate of a group."""

    def choices(self, population, weights):
        return [population[1]]


class _LastSeat:
    def choices(self, population, weights):
        return [population[-1]]


def test_the_artist_seat_is_drawn_not_argmax():
    scores = np.array([5.0, 4.9, 4.8, 0.0], dtype=np.float32)
    rows = [
        {"artist": "A", "album_artist": "A", "album_id": "a1"},
        {"artist": "A", "album_artist": "A", "album_id": "a2"},
        {"artist": "A", "album_artist": "A", "album_id": "a3"},
        {"artist": "B", "album_artist": "B", "album_id": "b1"},
    ]
    wide = config.Station(id="x", name="X", pick_k=2)
    got = [int(i) for i in rank.top_candidates(scores, wide, rows=rows,
                                               rng=_SecondSeat())]
    # A's seat is its second song, not its argmax; B keeps its only one.
    assert got == [1, 3]


def test_a_lower_draw_can_lose_the_artist_its_seat():
    scores = np.array([5.0, 1.0, 4.0], dtype=np.float32)
    rows = [
        {"artist": "A", "album_artist": "A", "album_id": "a1"},
        {"artist": "A", "album_artist": "A", "album_id": "a2"},
        {"artist": "B", "album_artist": "B", "album_id": "b1"},
    ]
    one = config.Station(id="x", name="X", pick_k=1)
    got = [int(i) for i in rank.top_candidates(scores, one, rows=rows,
                                               rng=_LastSeat())]
    # A's draw is its weak second song, so B's seat scores higher.
    assert got == [2]


def test_only_the_artists_best_four_are_drawable():
    scores = np.array([10.0, 9.9, 9.8, 9.7, 9.6, 9.5], dtype=np.float32)
    rows = [{"artist": "A", "album_artist": "A", "album_id": f"a{i}"}
            for i in range(6)]
    one = config.Station(id="x", name="X", pick_k=1)
    got = [int(i) for i in rank.top_candidates(scores, one, rows=rows,
                                               rng=_LastSeat())]
    # The last of the top four, not the last of the catalogue.
    assert got == [3]


def test_the_pool_uses_the_artist_keys_the_caller_passed():
    scores = np.array([5.0, 4.0, 3.0], dtype=np.float32)
    rows = [
        {"artist": "A", "album_artist": "A", "album_id": "x"},
        {"artist": "A", "album_artist": "A", "album_id": "x2"},
        {"artist": "B", "album_artist": "B", "album_id": "y"},
    ]
    wide = config.Station(id="x", name="X", pick_k=2)
    # The row names would collapse 0 and 1 onto one artist; the caller's keys do not.
    got = [int(i) for i in rank.top_candidates(
        scores, wide, rows=rows, artists=["A", "A2", "B"])]
    assert got == [0, 1]


def test_a_sampled_seat_on_a_shared_album_is_skipped():
    scores = np.array([10.0, 1.0, 9.0, 8.0], dtype=np.float32)
    rows = [
        {"artist": "A", "album_artist": "A", "album_id": "shared"},
        {"artist": "A", "album_artist": "A", "album_id": "a2"},
        {"artist": "B", "album_artist": "B", "album_id": "shared"},
        {"artist": "C", "album_artist": "C", "album_id": "c1"},
    ]
    wide = config.Station(id="x", name="X", pick_k=2)
    got = [int(i) for i in rank.top_candidates(scores, wide, rows=rows,
                                               rng=_FirstSeat())]
    # A takes the shared album; B's drawn seat collides, so C fills the next one.
    assert got == [0, 3]


def test_argmax_ignores_the_seat_draw():
    scores = np.array([5.0, 4.0, 9.0], dtype=np.float32)
    rows = [
        {"artist": "A", "album_artist": "A", "album_id": "a1"},
        {"artist": "A", "album_artist": "A", "album_id": "a2"},
        {"artist": "B", "album_artist": "B", "album_id": "b1"},
    ]
    best = config.Station(id="x", name="X", pick_mode="argmax")
    got = [int(i) for i in rank.top_candidates(scores, best, rows=rows,
                                               rng=_LastSeat())]
    assert got == [2]


def test_artist_rank_counts_only_the_artists_own_higher_songs():
    scores = np.array([5.0, 4.0, 3.0, 9.0], dtype=np.float32)
    rows = [
        {"artist": "A", "album_artist": "A"},
        {"artist": "A", "album_artist": "A"},
        {"artist": "A", "album_artist": "A"},
        {"artist": "B", "album_artist": "B"},
    ]
    assert rank._artist_rank(scores, rows, 0) == 1
    assert rank._artist_rank(scores, rows, 1) == 2
    assert rank._artist_rank(scores, rows, 2) == 3
    assert rank._artist_rank(scores, rows, 3) == 1
    assert rank._artist_rank(
        scores, [{"artist": "", "album_artist": ""}], 0) is None


def test_artist_rank_breaks_ties_by_candidate_order():
    scores = np.array([5.0, 5.0, 4.0], dtype=np.float32)
    rows = [{"artist": "A", "album_artist": "A"}] * 3
    assert rank._artist_rank(scores, rows, 0) == 1
    assert rank._artist_rank(scores, rows, 1) == 2
    assert rank._artist_rank(scores, rows, 2) == 3


def test_a_tiny_station_relaxes_rather_than_going_empty(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    _history(station, [f"t{i:02d}" for i in range(40)])
    # Only the three most recent tracks exist, so the ladder has to open up.
    with lib.conn:
        lib.conn.execute("DELETE FROM tracks WHERE id NOT IN ('t37','t38','t39')")
    got = rank.candidates(lib, station)
    assert got, "a pick must never be empty while the station has tracks"


def test_no_embeddings_is_a_guarded_random_draw(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    lib.caches.embeddings = lambda: None
    lib.caches.ranker = lambda: FakeRanker()
    _history(station, ["t09"])
    pick = rank.pick_next(lib, station, rng=random.Random(0))
    assert pick is not None and pick.strategy == "random"
    assert pick.coverage == 0.0


def test_low_coverage_falls_back_to_random(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    lib.caches.embeddings = lambda: _embeddings(["t00", "t09"])
    lib.caches.ranker = lambda: FakeRanker()
    _history(station, ["t09"])
    pick = rank.pick_next(lib, station, rng=random.Random(0))
    assert pick.strategy == "random-partial"
    assert 0 < pick.coverage < config.ANALYSIS_COVERAGE_FLOOR


def _ten(lib):
    keep = tuple(f"t{i:02d}" for i in range(10))
    with lib.conn:
        lib.conn.execute(
            f"DELETE FROM tracks WHERE id NOT IN ({', '.join('?' * len(keep))})", keep)


def test_an_empty_context_is_random_even_with_full_coverage(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    _ten(lib)
    ids = [f"t{i:02d}" for i in range(10)]
    lib.caches.embeddings = lambda: _embeddings(ids)
    lib.caches.ranker = lambda: FakeRanker()
    pick = rank.pick_next(lib, station, rng=random.Random(0))
    assert pick.strategy == "random"


def test_argmax_takes_the_highest_score(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    _ten(lib)
    ids = [f"t{i:02d}" for i in range(10)]
    lib.caches.embeddings = lambda: _embeddings(ids)
    lib.caches.ranker = lambda: FakeRanker()
    _history(station, ["t09"])
    station = config.Station(id=station.id, name=station.name, pick_mode="argmax")
    pick = rank.pick_next(lib, station, rng=random.Random(0))
    assert pick.track.id == "t08"
    assert pick.strategy == "argmax"
    assert pick.coverage == 1.0


def test_top_k_only_samples_the_best_k(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    _ten(lib)
    ids = [f"t{i:02d}" for i in range(10)]
    lib.caches.embeddings = lambda: _embeddings(ids)
    lib.caches.ranker = lambda: FakeRanker()
    _history(station, ["t09"])
    station = config.Station(id=station.id, name=station.name,
                             pick_mode="topk", pick_k=3, pick_temperature=0.05)
    rng = random.Random(1)
    for _ in range(20):
        pick = rank.pick_next(lib, station, rng=rng)
        assert pick.track.id in {"t06", "t07", "t08"}


def test_an_empty_library_returns_none(tmp_path, monkeypatch):
    monkeypatch.setattr(config, "ANALYSIS", True)
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    conn = navidrome.connect(tmp_path / "index.db")
    lib = Library(conn)
    station = config.Station(id="empty", name="Empty")
    assert rank.pick_next(lib, station) is None


class RecordingRanker(FakeRanker):
    def __init__(self):
        self.context_lengths = []

    def score(self, context, candidates, chunk=8192):
        self.context_lengths.append(len(context))
        return super().score(context, candidates, chunk)


def test_the_simulation_appends_each_pick_to_the_context(lib, station, monkeypatch):
    from tools import simulate

    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    _ten(lib)
    ids = [f"t{i:02d}" for i in range(10)]
    lib.caches.embeddings = lambda: _embeddings(ids)
    ranker = RecordingRanker()
    lib.caches.ranker = lambda: ranker
    station = config.Station(id=station.id, name=station.name, pick_mode="argmax")

    result = simulate.simulate(station, 9, seed=0, start=["t09"], lib=lib)

    assert result["steps"] == 9
    assert result["distinct_tracks"] == 9
    cap = rank.CONTEXT
    assert ranker.context_lengths[:cap] == list(range(1, cap + 1))
    assert ranker.context_lengths[cap:] == [cap] * (len(ranker.context_lengths) - cap)
    assert result["artist_min_gap"] is None, "nine unique artists never repeat"


def test_a_queued_pick_is_blocked_but_not_in_the_context(lib, station, monkeypatch):
    _ten(lib)
    ids = [f"t{i:02d}" for i in range(10)]
    lib.caches.embeddings = lambda: _embeddings(ids)
    ranker = RecordingRanker()
    lib.caches.ranker = lambda: ranker

    rank.pick_next(lib, station, history=[{"id": "t09"}], queued=["t00"],
                   rng=random.Random(0))

    assert ranker.context_lengths == [1], "queued picks have not been listened to"
    recent = memory.read_recent(station, history=[{"id": "t09"}], queued=["t00"])
    assert "t00" in memory.guards(lib, station, recent=recent).ids


def test_artist_penalty_moves_the_pick(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    ids = [f"t{i:02d}" for i in range(45)]
    with lib.conn:
        lib.conn.execute(
            "UPDATE tracks SET artist = 'Repeat', album_artist = 'Repeat'"
            " WHERE id IN ('t27', 't28', 't44')")
    lib.caches.embeddings = lambda: _embeddings(ids)
    lib.caches.ranker = lambda: FakeRanker()
    station = config.Station(id=station.id, name=station.name,
                             pick_mode="argmax", penalize_artist=True,
                             penalize_year=False)

    pick = rank.pick_next(lib, station,
                          history=[{"id": tid} for tid in ids[:40]],
                          queued=[], rng=random.Random(0))

    # t44 has the highest raw score, but its artist appeared 11-12 picks ago:
    # recent enough for the recency-weighted penalty, old enough to clear the
    # hard artist guard.
    assert pick.track.id == "t43", pick.track.id
    assert pick.penalties == ("artist",)
    assert pick.detail()["top"] and len(pick.detail()["top"]) <= 8


def test_the_live_read_covers_the_soft_track_window(lib, station, monkeypatch):
    seen = {}
    real = memory.read_recent

    def spy(*args, **kwargs):
        seen["need"] = kwargs.get("need")
        return real(*args, **kwargs)

    monkeypatch.setattr(rank.memory, "read_recent", spy)
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    _ten(lib)
    shape = lib.caches.station_shape(station)
    rank.pick_next(lib, station, rng=random.Random(0))
    assert seen["need"] >= shape.track_repeat_window


def test_the_soft_track_penalty_survives_past_the_hard_window(
        lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    ids = [f"t{i:02d}" for i in range(10)]
    _ten(lib)
    lib.caches.embeddings = lambda: _embeddings(ids)
    lib.caches.ranker = lambda: FirstComponentRanker()
    station = config.Station(id=station.id, name=station.name,
                             pick_mode="argmax",
                             penalize_year=False, penalize_artist=False)
    # t09 is the raw top. It sits just past the hard track window but inside the
    # soft one: the track penalty must still cost it the pick. The recent picks
    # repeat three real ids so the ranker still gets a context.
    history = ([{"id": "t09"}]
               + [{"id": f"t0{i % 3}"} for i in range(48)])

    pick = rank.pick_next(lib, station, history=history, queued=[],
                          rng=random.Random(0))

    assert pick.track.id == "t08", pick.track.id
    assert "track" not in pick.penalty_detail, "a zero cost is not logged"
    shown = {entry["id"]: entry for entry in pick.detail()["top"]}
    assert shown["t09"]["raw"] - shown["t09"]["score"] > 1.0


def test_recent_counts_keys_the_album_artist_through_the_index(lib):
    # The guest credit is what the row and the SELECT have to agree on: drop
    # `album_artist` from recent_counts' column list and this is the test that
    # notices, while every pure `effective_artist` test keeps passing.
    with lib.conn:
        lib.conn.execute(
            "UPDATE tracks SET artist = 'Northwind feat. June Vale',"
            " album_artist = 'Northwind' WHERE id = 't00'")
    counts = penalties.recent_counts(lib, ["t00"], penalties.EraBuckets())
    assert dict(counts["artist"]) == {navidrome.name_key("Northwind"): 1}


def test_recent_counts_weight_newer_picks_more_heavily(lib):
    # The last 20 picks are 2010, the older 20 are 2000. Equal counts would
    # split the window 20/20; the recency weights must push the 2010 bucket
    # above 20 and leave the 2000 bucket below it.
    with lib.conn:
        lib.conn.execute(
            "UPDATE tracks SET year = 2000, mbz_year = 0"
            " WHERE id IN (%s)" % ",".join("?" * 20),
            [f"t{i:02d}" for i in range(20)],
        )
        lib.conn.execute(
            "UPDATE tracks SET year = 2010, mbz_year = 0"
            " WHERE id IN (%s)" % ",".join("?" * 20),
            [f"t{i:02d}" for i in range(20, 40)],
        )
    ids = [f"t{i:02d}" for i in range(40)]
    buckets = penalties.era_buckets(
        [{"year": 2000, "mbz_year": 0}] * 20
        + [{"year": 2010, "mbz_year": 0}] * 20)
    counts = penalties.recent_counts(lib, ids, buckets)
    old, new = buckets.of(2000), buckets.of(2010)
    assert counts["year"][new] > 20
    assert counts["year"][old] < 20
    assert sum(counts["year"].values()) == pytest.approx(40.0)


def test_year_escape_moves_the_pick_out_of_a_tight_era(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    ids = [f"t{i:02d}" for i in range(45)]
    with lib.conn:
        lib.conn.execute(
            "UPDATE tracks SET year = 2000, mbz_year = 0"
            " WHERE id IN ('t00','t01','t02','t03','t04','t05','t06','t07')")
        lib.conn.execute(
            "UPDATE tracks SET year = 2020, mbz_year = 0"
            " WHERE id NOT IN ('t00','t01','t02','t03','t04','t05','t06','t07')")
    lib.caches.embeddings = lambda: _embeddings(ids)
    lib.caches.ranker = lambda: FakeRanker()
    station = config.Station(id=station.id, name=station.name, pick_mode="argmax")
    year_escape.reset(station.id)
    pick = rank.pick_next(
        lib, station,
        history=[{"id": f"t{i:02d}"} for i in range(8)],
        queued=[], escape=True, rng=random.Random(0),
    )
    assert pick.track.year == 2020, pick.track.year
    assert pick.year == 2020
    assert pick.year_escape is True
    assert pick.post is not None
    assert "year" in pick.penalty_detail and "artist" in pick.penalty_detail


def test_live_calls_apply_the_year_escape_guard(lib, station, monkeypatch):
    called = {}
    def fake_apply(lib_, station_, rows, recent, **kwargs):
        called["yes"] = True
        return rows
    monkeypatch.setattr(year_escape, "apply", fake_apply)
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    _ten(lib)
    pick = rank.pick_next(lib, station, rng=random.Random(0))
    assert pick is not None
    assert called.get("yes"), "live pick_next must pass through the year-escape guard"


def _tags(energy=0.5, valence=0.5, instrumental=0.0):
    values = np.zeros(len(tag_store.TARGETS), dtype=np.float32)
    values[tag_store.TARGET["energy"]] = energy
    values[tag_store.TARGET["valence"]] = valence
    values[tag_store.TARGET["instrumentalness"]] = instrumental
    return values


def test_instrumental_filter_drops_tagged_candidates(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    ids = [f"t{i:02d}" for i in range(45)]
    lib.caches.embeddings = lambda: _embeddings(ids)
    lib.caches.ranker = lambda: FakeRanker()
    lib.caches.tags = lambda: {"t43": _tags(instrumental=0.1),
                               "t44": _tags(instrumental=0.9)}
    station = config.Station(id=station.id, name=station.name,
                             pick_mode="argmax", exclude_instrumental=True)
    pick = rank.pick_next(lib, station,
                          history=[{"id": tid} for tid in ids[:40]],
                          queued=[], rng=random.Random(0))
    assert pick.track.id == "t43", pick.track.id


def test_transition_penalty_moves_away_from_a_big_jump(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    ids = [f"t{i:02d}" for i in range(45)]
    lib.caches.embeddings = lambda: _embeddings(ids)
    lib.caches.ranker = lambda: FakeRanker()
    lib.caches.tags = lambda: {
        "t37": _tags(0.5, 0.5), "t38": _tags(0.5, 0.5),
        "t39": _tags(0.5, 0.5),
        "t43": _tags(0.5, 0.5), "t44": _tags(1.0, 1.0),
    }
    station = config.Station(id=station.id, name=station.name,
                             pick_mode="argmax", penalize_transition=True)
    pick = rank.pick_next(lib, station,
                          history=[{"id": tid} for tid in ids[:40]],
                          queued=[], rng=random.Random(0))
    assert pick.track.id == "t43", pick.track.id
    assert "transition" in pick.penalties


def test_station_duration_bounds_filter_candidates(lib, station):
    with lib.conn:
        lib.conn.execute("UPDATE tracks SET duration = 100 WHERE id = 't00'")
        lib.conn.execute("UPDATE tracks SET duration = 900 WHERE id = 't01'")
    got = {row["id"] for row in rank.candidates(lib, station)}
    assert {"t00", "t01"} <= got
    bounded = config.Station(id=station.id, name=station.name,
                             min_duration=150, max_duration=600)
    got = {row["id"] for row in rank.candidates(lib, bounded)}
    assert "t00" not in got and "t01" not in got
    assert "t02" in got


def test_the_context_stops_at_the_current_rotation(lib, station):
    ids = [f"t{i:02d}" for i in range(6)]
    embeddings = _embeddings(ids)
    history = [
        {"id": "t00", "source": "dj"},
        {"id": "t01", "source": "fallback_rotation"},
        {"id": "t02", "source": "dj"},
        {"id": "t03", "source": "fallback_rotation"},
        {"id": "t04", "source": "fallback_rotation"},  # the track on air
    ]

    context = rank._context(lib, station, embeddings, history=history, queued=[])

    assert [int(vector[0]) for vector in context] == [4], (
        "a rotation run is a gap: only the current track is context"
    )


def test_the_context_keeps_the_picks_before_a_current_rotation(lib, station):
    ids = [f"t{i:02d}" for i in range(6)]
    history = [
        {"id": "t00", "source": "dj"},
        {"id": "t01", "source": "dj"},
        {"id": "t02", "source": "fallback_rotation"},  # the track on air
    ]

    context = rank._context(lib, station, _embeddings(ids), history=history,
                            queued=[])

    assert [int(vector[0]) for vector in context] == [0, 1, 2]


def test_a_current_pick_after_a_rotation_starts_a_new_chain(lib, station):
    ids = [f"t{i:02d}" for i in range(6)]
    history = [
        {"id": "t00", "source": "dj"},
        {"id": "t01", "source": "fallback_rotation"},
        {"id": "t02", "source": "dj"},  # the track on air
    ]

    context = rank._context(lib, station, _embeddings(ids), history=history,
                            queued=[])

    assert [int(vector[0]) for vector in context] == [2], (
        "the rotation before the current pick breaks the chain"
    )


def test_the_context_never_includes_a_queued_pick(lib, station):
    ids = [f"t{i:02d}" for i in range(6)]
    context = rank._context(lib, station, _embeddings(ids),
                            history=[{"id": "t00"}], queued=["t05"])
    assert [int(vector[0]) for vector in context] == [0]


def test_a_pick_before_a_long_rotation_run_is_still_in_the_guard(lib, station):
    ids = [f"t{i:02d}" for i in range(6)]
    history = (
        [{"id": "t00", "source": "dj"},
         {"id": "t01", "source": "dj"}]
        + [{"id": "t02", "source": "fallback_rotation"}] * 28
        + [{"id": "t03", "source": "dj"}]
    )
    recent = memory.read_recent(station, history=history, queued=[])
    blocked = memory.guards(lib, station, recent=recent)

    context = rank._context(lib, station, _embeddings(ids), history=history,
                            queued=[])
    assert [int(vector[0]) for vector in context] == [3], (
        "the current pick is alone; the rotation run before it is a gap"
    )
    assert "t00" in blocked.ids, "the earlier pick is still in the track window"
    assert navidrome.name_key("A00") in blocked.artists, (
        "the earlier pick's artist is still in the artist window"
    )


def test_rotation_airings_are_not_in_the_guard_windows(lib, station):
    history = [
        {"id": "t00", "source": "dj"},
        {"id": "t01", "source": "fallback_rotation"},
        {"id": "t02", "source": "dj"},
    ]
    recent = memory.read_recent(station, history=history, queued=[])
    blocked = memory.guards(lib, station, recent=recent)

    assert {"t00", "t02"} <= blocked.ids
    assert "t01" not in blocked.ids, "a rotation airing is not guard history"
    assert navidrome.name_key("A01") not in blocked.artists


def test_a_simulated_history_has_no_sources_and_all_counts(lib, station):
    ids = [f"t{i:02d}" for i in range(6)]
    context = rank._context(
        lib, station, _embeddings(ids),
        history=[{"id": track_id} for track_id in ids[:3]], queued=[])
    assert [int(vector[0]) for vector in context] == [0, 1, 2]


def test_the_chain_penalty_moves_the_pick_off_a_fragment(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    ids = [f"t{i:02d}" for i in range(45)]
    with lib.conn:
        lib.conn.execute(
            "UPDATE tracks SET duration = 100 WHERE id IN ('t39', 't44')")
        lib.conn.execute(
            "UPDATE tracks SET duration = 300 WHERE id NOT IN ('t39', 't44')")
    lib.caches.embeddings = lambda: _embeddings(ids)
    lib.caches.ranker = lambda: FirstComponentRanker()
    station = config.Station(id=station.id, name=station.name, pick_mode="argmax")

    pick = rank.pick_next(lib, station,
                          history=[{"id": tid} for tid in ids[:40]],
                          queued=[], rng=random.Random(0))

    # t44 has the highest raw score and is short, but t39 on air is short too:
    # the long alternative wins.
    assert pick.track.id == "t43", pick.track.id
    assert pick.penalties[-1] == "fragment chain", "the pick says the chain rule fired"
    assert pick.year == 2000
    assert pick.post is not None
    assert pick.penalty_detail["fragment chain"] == 0.0

    raw = rank.pick_next(lib, station,
                         history=[{"id": tid} for tid in ids[:40]],
                         queued=[], rng=random.Random(0), chain=False)
    assert raw.track.id == "t44", "without the rule the raw top wins"


def test_a_fragment_after_a_long_track_is_still_allowed(lib, station, monkeypatch):
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    ids = [f"t{i:02d}" for i in range(45)]
    with lib.conn:
        lib.conn.execute("UPDATE tracks SET duration = 100 WHERE id = 't44'")
        lib.conn.execute(
            "UPDATE tracks SET duration = 300 WHERE id != 't44'")
    lib.caches.embeddings = lambda: _embeddings(ids)
    lib.caches.ranker = lambda: FirstComponentRanker()
    station = config.Station(id=station.id, name=station.name, pick_mode="argmax")

    pick = rank.pick_next(lib, station,
                          history=[{"id": tid} for tid in ids[:40]],
                          queued=[], rng=random.Random(0))

    assert pick.track.id == "t44", pick.track.id
    assert "fragment chain" not in pick.penalties
    assert "fragment chain" not in pick.penalty_detail

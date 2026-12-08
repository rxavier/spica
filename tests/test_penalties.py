"""Repeat penalties, equal-population eras and the simple top-k choice."""

from __future__ import annotations

from collections import Counter

import numpy as np
import pytest

from spica import config
from spica.picker import penalties, rank


def rows(years):
    return [{"genre": "Rock", "year": year, "mbz_year": 0, "artist": "A"}
            for year in years]


def test_era_buckets_are_equal_population():
    years = [2000 + i // 10 for i in range(100)]
    buckets = penalties.era_buckets(rows(years))
    counts = Counter(buckets.of(year) for year in years)
    assert len(counts) == 10
    assert all(9 <= count <= 11 for count in counts.values())


def test_a_clustered_library_gets_slices_of_its_own_range():
    years = [2008 + i // 20 for i in range(100)]  # five years, 20 each
    buckets = penalties.era_buckets(rows(years))
    counts = Counter(buckets.of(year) for year in years)
    assert len(counts) == 5, "only five distinct years are meaningful"
    assert all(count == 20 for count in counts.values())


def test_year_zero_is_not_an_era():
    buckets = penalties.era_buckets(rows([0, 0, 0]))
    assert not buckets
    assert buckets.of(0) is None
    assert buckets.of(1999) is None


def test_new_station_defaults():
    station = config.Station(id="x", name="X")
    assert station.pick_mode == "topk"
    assert station.pick_k == 16
    assert station.pick_temperature == 0.5
    assert station.penalize_genre is False
    assert station.penalize_year is True
    assert station.penalize_artist is True


def test_toggles_are_independent_and_ordered():
    off = config.Station(id="x", name="X", penalize_year=False,
                         penalize_artist=False)
    assert penalties.enabled(off) == ()
    both = config.Station(id="x", name="X", penalize_artist=True,
                          penalize_genre=True, penalize_year=True)
    assert penalties.enabled(both) == ("genre", "year", "artist")


def test_no_penalty_without_toggles():
    recent = rows([2000, 2000, 2000])
    buckets = penalties.era_buckets(recent)
    counts = {"genre": Counter({"Rock": 3}), "year": Counter(),
              "artist": Counter({"A": 3})}
    got = penalties.penalty_for_rows(recent, counts, buckets, ())
    assert np.array_equal(got, np.zeros(3))


def test_penalties_follow_the_recent_share():
    candidates = [
        {"genre": "Rock", "year": 2000, "mbz_year": 0, "artist": "A"},
        {"genre": "Pop", "year": 2010, "mbz_year": 0, "artist": "B"},
    ]
    buckets = penalties.era_buckets(candidates)
    a = penalties.effective_artist(candidates[0])
    counts = {"genre": Counter({"Rock": 8}), "year": Counter(),
              "artist": Counter({a: 4})}
    got = penalties.penalty_for_rows(
        candidates, counts, buckets, ("genre", "year", "artist"))
    assert got[0] > 0
    assert got[1] == 0
    # The artist ramp is the steepest: four airings cost more than eight of a genre.
    genre_only = penalties.penalty_for_rows(
        candidates, counts, buckets, ("genre",))
    artist_only = penalties.penalty_for_rows(
        candidates, counts, buckets, ("artist",))
    assert artist_only[0] > genre_only[0]


def test_the_first_repeat_is_penalized():
    candidates = [{"genre": "", "year": 0, "mbz_year": 0, "artist": "A"}]
    counts = {"genre": Counter(), "year": Counter(),
              "artist": Counter({penalties.effective_artist(candidates[0]): 1})}
    got = penalties.penalty_for_rows(
        candidates, counts, penalties.EraBuckets(), ("artist",))
    assert got[0] == pytest.approx(penalties.axis_penalty("artist", 1))
    assert got[0] > 0


def test_every_axis_reaches_the_same_cap():
    for axis, ramp in penalties.RAMP.items():
        airings = round(penalties.CAP / ramp)
        assert penalties.axis_penalty(axis, airings) == pytest.approx(penalties.CAP)
        # Above the cap it stays there: the ladder can zero the artist window and
        # push a count past anything the guards allow.
        assert penalties.axis_penalty(axis, 400) == pytest.approx(penalties.CAP)


def test_the_artist_key_is_the_guard_key():
    # A guest credit is the same artist to the guard, so it is the same artist here:
    # the album artist wins, and case or punctuation differences do not split counts.
    guest = {"genre": "", "year": 0, "mbz_year": 0,
             "album_artist": "The Beatles", "artist": "The Beatles feat. Billy"}
    plain = {"genre": "", "year": 0, "mbz_year": 0,
             "album_artist": "the beatles", "artist": "The Beatles"}
    assert penalties.effective_artist(guest) == penalties.effective_artist(plain)
    counts = {"genre": Counter(), "year": Counter(),
              "artist": Counter({penalties.effective_artist(plain): 1})}
    got = penalties.penalty_for_rows(
        [guest], counts, penalties.EraBuckets(), ("artist",))
    assert got[0] == pytest.approx(penalties.axis_penalty("artist", 1))


def test_a_row_with_no_artist_has_no_key():
    assert penalties.effective_artist({"genre": "", "year": 0}) == ""
    assert penalties.effective_artist({"album_artist": "", "artist": ""}) == ""


def test_bucket_penalty_uses_the_stations_own_era_edges():
    candidates = [
        {"genre": "", "year": 2000, "mbz_year": 0, "artist": "A"},
        {"genre": "", "year": 2010, "mbz_year": 0, "artist": "B"},
    ]
    buckets = penalties.era_buckets(candidates)
    low = buckets.of(2000)
    counts = {"genre": Counter(), "year": Counter({low: 9}), "artist": Counter()}
    got = penalties.penalty_for_rows(candidates, counts, buckets, ("year",))
    assert got[0] > 0
    assert got[1] == 0


def test_station_duration_bounds_are_validated():
    station = config.Station(id="x", name="X", min_duration=60, max_duration=600)
    assert station.min_duration == 60
    with pytest.raises(ValueError):
        config.Station(id="x", name="X", min_duration=600, max_duration=60)
    with pytest.raises(ValueError):
        config.Station(id="x", name="X", min_duration=-1)


def test_top_candidates_is_argmax_or_top_k():
    scores = np.array([5, 1, 4, 3, 2], dtype=np.float32)
    best = config.Station(id="x", name="X", pick_mode="argmax")
    assert list(rank.top_candidates(scores, best)) == [0]
    top = config.Station(id="x", name="X", pick_k=3)
    got = [int(i) for i in rank.top_candidates(scores, top)]
    assert got[:3] == [0, 2, 3]
    assert len(got) == 3


def test_transition_penalty_measures_the_last_tagged_track():
    import numpy as np

    from spica import tags as tag_store

    def tag(energy, valence):
        values = np.zeros(len(tag_store.TARGET), dtype=np.float32)
        values[tag_store.TARGET["energy"]] = energy
        values[tag_store.TARGET["valence"]] = valence
        return values

    rows = [{"id": "close"}, {"id": "far"}]
    tag_map = {"last": tag(0.5, 0.5), "close": tag(0.55, 0.6), "far": tag(0.9, 0.1)}
    penalty = penalties.transition_penalty(rows, tag_map, ["last"])

    assert penalty[0] == 0.0, "inside the deadband"
    assert penalty[1] == pytest.approx(8.0 * (0.4 - 0.15))

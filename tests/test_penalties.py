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
    for axis in ("genre", "year"):
        assert penalties.axis_penalty(
            axis, penalties.REPEAT_WINDOW) == pytest.approx(penalties.CAP)
        assert penalties.axis_penalty(axis, 400) == pytest.approx(penalties.CAP)
    airings = round(penalties.CAP / penalties.RAMP["artist"])
    assert penalties.axis_penalty("artist", airings) == pytest.approx(penalties.CAP)
    # Above the cap it stays there: the ladder can zero the artist window and
    # push a count past anything the guards allow.
    assert penalties.axis_penalty("artist", 400) == pytest.approx(penalties.CAP)


def test_the_track_axis_costs_the_cap_over_four_airings():
    assert penalties.axis_penalty("track", 1) == pytest.approx(2.0)
    assert penalties.axis_penalty("track", 4) == pytest.approx(penalties.CAP)
    assert penalties.axis_penalty("track", 400) == pytest.approx(penalties.CAP)


def test_track_counts_weight_newer_airings_more_heavily():
    counts = penalties.track_counts(["old", "new"], half_life=1)
    assert counts["new"] > counts["old"]
    assert sum(counts.values()) == pytest.approx(2.0)


def test_track_counts_sum_every_airing_of_the_same_id():
    counts = penalties.track_counts(["a", "b", "a"], half_life=1)
    ages = np.arange(2, -1, -1, dtype=np.float32)
    raw = np.power(0.5, ages, dtype=np.float32)
    weights = raw * (3.0 / raw.sum())
    assert counts["a"] == pytest.approx(float(weights[0] + weights[2]))
    assert counts["b"] == pytest.approx(float(weights[1]))
    assert sum(counts.values()) == pytest.approx(3.0)


def test_track_penalty_keys_on_the_track_id():
    candidates = [{"id": "a"}, {"id": "b"}]
    got = penalties.track_penalty_for_rows(
        candidates, Counter({"a": 1.0}), window=96)
    assert got[0] == pytest.approx(penalties.axis_penalty("track", 1.0, 96))
    assert got[1] == 0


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
    scale = penalties.TransitionScale(energy=0.5, valence=0.5,
                                      acousticness=0.5, danceability=0.5, bpm=0.5)
    penalty = penalties.transition_penalty(rows, tag_map, {}, scale, ["last"])

    assert penalty[0] == 0.0, "inside the deadband"
    assert penalty[1] == pytest.approx(
        8.0 * (0.4 * (0.8 - 0.75) + 0.2 * (0.8 - 0.75)))


def test_transition_penalty_uses_bpm_within_an_octave():
    rows = [{"id": "candidate"}]
    scale = penalties.TransitionScale(bpm=0.2)
    penalty = penalties.transition_penalty(
        rows, {}, {"last": 120.0, "candidate": 160.0}, scale, ["last"])

    assert penalty[0] == pytest.approx(
        8.0 * 0.1 * (0.415 / 0.2 - 0.75), abs=0.01)


def test_transition_penalty_folds_half_time_bpm():
    rows = [{"id": "candidate"}]
    scale = penalties.TransitionScale(bpm=0.2)
    penalty = penalties.transition_penalty(
        rows, {}, {"last": 120.0, "candidate": 240.0}, scale, ["last"])

    assert penalty[0] == 0.0, "240 is 120 at double time, not a tempo jump"


def _durations(values):
    return [{"duration": value} for value in values]


def test_the_short_tail_is_the_station_own_bottom_decile():
    # Same 130s track: ordinary pacing for a short-form library, the short tail
    # of a long-form one.
    short_form = penalties.duration_cdf(
        _durations([90, 100, 110, 120, 130, 140, 150, 160, 170, 180]))
    long_form = penalties.duration_cdf(
        _durations([140, 180, 220, 260, 300, 340, 380, 420, 460, 500]))

    assert short_form.shortness(130) == 0.0
    assert long_form.shortness(140) > 0.0


def test_an_unknown_duration_is_never_short():
    cdf = penalties.duration_cdf(_durations([100, 200, 300]))
    assert cdf.shortness(0) == 0.0
    assert cdf.shortness(None) == 0.0


def test_the_chain_penalty_needs_a_short_track_on_both_sides():
    cdf = penalties.duration_cdf(_durations([100] + [300] * 99))
    short = _durations([100])
    long = _durations([300])

    assert penalties.chain_penalty(short, cdf, 300)[0] == 0.0
    assert penalties.chain_penalty(long, cdf, 300)[0] == 0.0
    assert penalties.chain_penalty(long, cdf, 100)[0] == 0.0
    assert penalties.chain_penalty(short, cdf, 100)[0] > 0.0


def test_the_chain_penalty_scales_with_weight():
    cdf = penalties.duration_cdf(_durations([100] + [300] * 99))
    short = _durations([100])
    heavy = penalties.chain_penalty(short, cdf, 100, weight=8.0)[0]
    light = penalties.chain_penalty(short, cdf, 100, weight=4.0)[0]
    assert heavy == pytest.approx(light * 2)


def test_a_narrow_library_still_has_a_short_tail():
    # 100-145s is all "short" in absolute terms, but the tail is still the tail.
    cdf = penalties.duration_cdf(
        _durations([100, 105, 110, 115, 120, 125, 130, 135, 140, 145]))
    assert cdf.shortness(100) == pytest.approx(0.5)
    assert cdf.shortness(130) == 0.0


def test_a_block_of_identical_durations_is_never_short():
    # The midpoint of a tie block larger than the decile crosses Q.
    cdf = penalties.duration_cdf(_durations([180] * 100))
    assert cdf.shortness(180) == 0.0


def test_the_genre_and_year_ramp_use_the_station_window():
    assert penalties.axis_penalty("year", 40, window=40) == pytest.approx(8.0)
    assert penalties.axis_penalty("year", 40, window=80) == pytest.approx(4.0)
    # The artist ramp is fixed at one logit per weighted airing, independent of
    # the genre/year window.
    assert penalties.axis_penalty("artist", 4, window=80) == pytest.approx(4.0)


def test_transition_scale_uses_the_station_iqr():
    import numpy as np

    from spica import tags as tag_store

    def tag(energy, valence, acousticness, danceability):
        values = np.zeros(len(tag_store.TARGET), dtype=np.float32)
        for name, value in (("energy", energy), ("valence", valence),
                            ("acousticness", acousticness),
                            ("danceability", danceability)):
            values[tag_store.TARGET[name]] = value
        return values

    rows = [{"id": f"t{i}"} for i in range(10)]
    tag_map = {f"t{i}": tag(i / 10, i / 10, i / 10, i / 10)
               for i in range(10)}
    bpm_map = {f"t{i}": 100 + i * 10 for i in range(10)}

    scale = penalties.transition_scale(rows, tag_map, bpm_map)

    assert scale.energy == pytest.approx(0.45)
    assert scale.valence == pytest.approx(0.45)
    assert scale.acousticness == pytest.approx(0.45)
    assert scale.danceability == pytest.approx(0.45)
    log_bpm = np.log2([100 + i * 10 for i in range(10)])
    expected = np.percentile(log_bpm, 75) - np.percentile(log_bpm, 25)
    assert scale.bpm == pytest.approx(expected)

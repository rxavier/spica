"""Variation budgets: equal-population eras, frequency triggers and the capped pool."""

from __future__ import annotations

from collections import Counter

import numpy as np
import pytest

from spica import config
from spica.picker import rank, variety


def rows(years):
    return [{"genre": "Rock", "year": year, "mbz_year": 0} for year in years]


def test_era_buckets_are_equal_population():
    years = [2000 + i // 10 for i in range(100)]
    buckets = variety.era_buckets(rows(years))
    counts = Counter(buckets.of(year) for year in years)
    assert len(counts) == 10
    assert all(9 <= count <= 11 for count in counts.values())


def test_a_clustered_library_gets_slices_of_its_own_range():
    years = [2008 + i // 20 for i in range(100)]  # five years, 20 each
    buckets = variety.era_buckets(rows(years))
    counts = Counter(buckets.of(year) for year in years)
    assert len(counts) == 5, "only five distinct years are meaningful"
    assert all(count == 20 for count in counts.values())


def test_year_zero_is_not_an_era():
    buckets = variety.era_buckets(rows([0, 0, 0]))
    assert not buckets
    assert buckets.of(0) is None
    assert buckets.of(1999) is None


def test_the_trigger_is_a_share_of_the_window():
    station = config.Station(id="x", name="X", variety_mode="capped",
                             variety_window=10, variety_trigger=0.4)
    recent = [("Rock", index) for index in range(4)]
    recent += [("Pop", 10 + index) for index in range(6)]
    budget = variety.budgets(recent, station)
    assert "Rock" in budget.genres
    assert not any(era is not None and era in budget.eras for _, era in recent[:4])


def test_three_rock_picks_are_not_over_budget():
    station = config.Station(id="x", name="X", variety_mode="capped",
                             variety_window=10, variety_trigger=0.4)
    recent = [("Rock", index) for index in range(3)]
    recent += [("Pop", 10 + index) for index in range(7)]
    assert "Rock" not in variety.budgets(recent, station).genres


def test_variety_off_has_no_budget():
    station = config.Station(id="x", name="X", variety_mode="off")
    recent = [("Rock", 1)] * 10
    assert not variety.budgets(recent, station)


def test_the_capped_pool_limits_the_over_budget_genre():
    station = config.Station(id="x", name="X", variety_mode="capped",
                             pick_k=6, variety_cap=0.4)
    scores = np.arange(12, 0, -1, dtype=np.float32)  # the six Rock first
    keys = [("Rock", 0)] * 6 + [("Pop", 1)] * 6
    budget = variety.Budget(genres=frozenset({"Rock"}), mode="capped")
    top = rank.top_candidates(scores, station, keys=keys, budget=budget)
    assert len(top) == 6
    assert sum(1 for index in top if keys[int(index)][0] == "Rock") <= 2
    assert sum(1 for index in top if keys[int(index)][0] == "Pop") == 4


def test_the_cap_relaxes_when_there_are_not_enough_others():
    station = config.Station(id="x", name="X", variety_mode="capped",
                             pick_k=4, variety_cap=0.5)
    scores = np.arange(4, 0, -1, dtype=np.float32)
    keys = [("Rock", 0)] * 4
    budget = variety.Budget(genres=frozenset({"Rock"}), mode="capped")
    top = rank.top_candidates(scores, station, keys=keys, budget=budget)
    assert len(top) == 4, "a single-genre station still fills the k"


def test_station_variety_controls_are_validated():
    station = config.Station(id="x", name="X", variety_mode="pause",
                             variety_window=8, variety_trigger=0.5, variety_cap=0.3)
    assert station.variety_mode == "pause"
    with pytest.raises(ValueError):
        config.Station(id="x", name="X", variety_mode="sometimes")
    with pytest.raises(ValueError):
        config.Station(id="x", name="X", variety_window=2)
    with pytest.raises(ValueError):
        config.Station(id="x", name="X", variety_trigger=2)
    with pytest.raises(ValueError):
        config.Station(id="x", name="X", variety_cap=0)

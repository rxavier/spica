"""The simulation-only samplers: installed over rank, never in the picker."""

from __future__ import annotations

import random

import numpy as np

from spica import config
from spica.picker import rank
from tools.simulate import Sampler


def _station(**changes):
    fields = dict(id="x", name="X", pick_temperature=1.0, pick_k=3)
    fields.update(changes)
    return config.Station(**fields)


def _rows(count):
    return [
        {"album_artist": f"A{i}", "artist": f"A{i}", "album_id": f"al{i}"}
        for i in range(count)
    ]


def test_the_sampler_restores_the_production_functions():
    top, draw = rank.top_candidates, rank._draw
    with Sampler(min_p=0.01):
        assert rank.top_candidates is not top
        assert rank._draw is not draw
    assert rank.top_candidates is top and rank._draw is draw


def test_the_installed_sampler_draws_through_the_saved_production_draw():
    sampler = Sampler(min_p=0.0, pool=3)
    scores = np.array([10.0, 9.0, 8.0], dtype=np.float32)
    station = _station()
    with sampler:
        chosen = sampler.draw(scores, np.array([0, 1, 2]), station,
                              random.Random(0))
    assert int(chosen) in {0, 1, 2}


def test_min_p_drops_candidates_below_its_share_of_the_top():
    scores = np.array([10.0, 9.0, 0.0], dtype=np.float32)
    station = _station()
    sampler = Sampler(min_p=0.01, pool=3)
    pool = sampler.top_candidates(scores, station, rows=_rows(3))
    chosen = sampler.draw(scores, pool, station, random.Random(0))
    assert int(chosen) in {0, 1}, "the 4e-5 tail must not survive min-p 0.01"
    assert sampler.pool_sizes == [2]


def test_a_permissive_min_p_keeps_the_whole_pool():
    scores = np.array([10.0, 9.9, 9.8], dtype=np.float32)
    station = _station()
    sampler = Sampler(min_p=0.01, pool=3)
    pool = sampler.top_candidates(scores, station, rows=_rows(3))
    sampler.draw(scores, pool, station, random.Random(0))
    assert sampler.pool_sizes == [3]


def test_the_wide_pool_is_deduped_to_one_track_per_artist():
    scores = np.array([10.0, 9.0, 8.0, 7.0], dtype=np.float32)
    rows = [
        {"album_artist": "A", "artist": "A", "album_id": "x"},
        {"album_artist": "A", "artist": "A", "album_id": "x"},
        {"album_artist": "B", "artist": "B", "album_id": "y"},
        {"album_artist": "C", "artist": "C", "album_id": "z"},
    ]
    sampler = Sampler(min_p=0.01, pool=3)
    pool = sampler.top_candidates(scores, _station(pick_k=3), rows=rows)
    assert [int(i) for i in pool] == [0, 2, 3]


class _SecondSeat:
    def choices(self, population, weights):
        return [population[1]]


def test_the_min_p_pool_forwards_rng_to_the_seat_draw():
    scores = np.array([10.0, 9.9, 9.0, 8.9], dtype=np.float32)
    rows = [
        {"album_artist": "A", "artist": "A", "album_id": "a1"},
        {"album_artist": "A", "artist": "A", "album_id": "a2"},
        {"album_artist": "B", "artist": "B", "album_id": "b1"},
        {"album_artist": "B", "artist": "B", "album_id": "b2"},
    ]
    sampler = Sampler(min_p=0.01, pool=2)
    pool = sampler.top_candidates(scores, _station(pick_k=2), rows=rows,
                                  rng=_SecondSeat())
    assert [int(i) for i in pool] == [1, 3]

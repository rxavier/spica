"""The extractor parity comparison: shared scalars, misses, deltas and noise."""

from __future__ import annotations

import pytest

from tools.compare_extractor import compare_samples, compare_scalars


def test_identical_outputs_pass():
    result = compare_scalars(["a", "b"], [1.0, 2.0], ["a", "b"], [1.0, 2.0])
    assert result["shared"] == 2 and not result["missing"] and not result["over"]
    assert result["max_relative"] == 0.0


def test_a_shift_over_tolerance_is_reported():
    result = compare_scalars(["a"], [1.0], ["a"], [1.1], tolerance=1e-3)
    assert result["over"][0]["name"] == "a"
    assert result["max_relative_at"] == "a"


def test_a_missing_scalar_is_reported_even_when_the_others_match():
    result = compare_scalars(["a", "b"], [1.0, 2.0], ["a"], [1.0])
    assert result["missing"] == ["b"]
    assert result["shared"] == 1


def test_run_to_run_noise_is_not_a_difference():
    """The extractor wobbles by a few percent run to run; medians absorb it."""
    result = compare_samples(
        ["a"], [[1.00], [1.03], [0.97]],
        ["a"], [[1.01], [1.02], [0.99]],
    )
    assert not result["over"]
    assert result["runs"] == 3
    assert result["max_within"] == pytest.approx(0.06)


def test_medians_inside_each_other_range_are_noise():
    """The re-review's centroid example: medians differ but the ranges overlap."""
    a = [[55347], [58000], [60000], [62000], [63526]]
    b = [[57890], [59000], [60500], [61500], [62422]]

    result = compare_samples(["a"], a, ["a"], b)
    assert not result["over"]
    assert result["max_relative"] > 0


def test_a_shift_past_the_noise_gate_is_reported():
    result = compare_samples(["a"], [[1.0]] * 3, ["a"], [[1.5]] * 3)
    assert result["over"][0]["name"] == "a"
    assert result["over"][0]["delta"] == pytest.approx(0.5)


def test_the_absolute_floor_absorbs_a_near_zero_wobble():
    result = compare_samples(["a"], [[0.0]], ["a"], [[5e-4]], epsilon=1e-3)
    assert not result["over"]

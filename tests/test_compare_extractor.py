"""The extractor parity comparison: shared scalars, misses, and deltas."""

from __future__ import annotations

from tools.compare_extractor import compare_scalars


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

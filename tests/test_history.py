"""The ledger labels: a queued pick is a Pick, a rotation airing is a Rotation."""

from __future__ import annotations

from spica.web.shared import SOURCE_LABELS


def test_the_ui_calls_a_queued_pick_a_pick():
    assert SOURCE_LABELS["dj"] == "Pick"
    assert SOURCE_LABELS["fallback_rotation"] == "Rotation"

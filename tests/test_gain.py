"""One static gain per track, from the extractor's replay gain."""

from __future__ import annotations

import pytest

from spica import config, gain


def test_lufs_and_the_target(monkeypatch):
    monkeypatch.setattr(config, "LOUDNESS", True)
    assert gain.lufs(-6.0) == -12.0
    assert gain.db(-6.0) == -2.0          # -12 LUFS to a -14 target
    assert gain.db(0.0) == 4.0            # -18 LUFS, lifted to -14
    assert gain.db(None) is None


def test_boost_and_cut_are_clamped(monkeypatch):
    monkeypatch.setattr(config, "LOUDNESS", True)
    assert gain.db(20.0) == config.LOUDNESS_MAX_BOOST_DB
    assert gain.db(-30.0) == -config.LOUDNESS_MAX_CUT_DB


def test_off_means_no_gain(monkeypatch):
    monkeypatch.setattr(config, "LOUDNESS", False)
    assert gain.db(-6.0) is None
    assert gain.annotate("http://navidrome/a", -6.0) == "http://navidrome/a"


def test_the_annotation_is_liquidsoaps(monkeypatch):
    monkeypatch.setattr(config, "LOUDNESS", True)
    assert gain.annotate("http://navidrome/a", -6.0) == (
        'annotate:liq_amplify="-2.0 dB":http://navidrome/a')


def test_cue_joins_the_existing_annotation(monkeypatch):
    annotated = 'annotate:liq_amplify="-2.0 dB":http://navidrome/a'
    assert gain.with_cue(annotated, 12.34) == (
        'annotate:liq_cue_in=12.3,liq_amplify="-2.0 dB":http://navidrome/a')
    assert gain.with_cue("http://navidrome/a", 0) == (
        "annotate:liq_cue_in=0.0:http://navidrome/a")


def test_station_picker_controls_are_validated():
    station = config.Station(id="x", name="X", pick_mode="argmax", pick_k=64,
                             pick_temperature=0.5)
    assert station.pick_mode == "argmax"
    with pytest.raises(ValueError):
        config.Station(id="x", name="X", pick_mode="best")
    with pytest.raises(ValueError):
        config.Station(id="x", name="X", pick_k=0)
    with pytest.raises(ValueError):
        config.Station(id="x", name="X", pick_temperature=9)

"""Station settings: the defaults a hand-written stations.json inherits."""

from __future__ import annotations

from spica import config


def test_a_station_defaults_to_always_picking(tmp_path):
    path = tmp_path / "stations.json"
    path.write_text('{"stations": [{"id": "x", "name": "X"}]}', encoding="utf-8")
    assert config.load_stations(path)[0].always_pick is True


def test_a_station_can_opt_out_of_always_picking(tmp_path):
    path = tmp_path / "stations.json"
    path.write_text(
        '{"stations": [{"id": "x", "name": "X", "always_pick": false}]}',
        encoding="utf-8")
    assert config.load_stations(path)[0].always_pick is False

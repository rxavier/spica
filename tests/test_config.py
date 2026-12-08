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


def test_a_station_inherits_the_new_picker_defaults(tmp_path):
    path = tmp_path / "stations.json"
    path.write_text('{"stations": [{"id": "x", "name": "X"}]}', encoding="utf-8")
    station = config.load_stations(path)[0]
    assert station.pick_mode == "topk"
    assert station.pick_k == 16
    assert station.pick_temperature == 0.5
    assert station.penalize_genre is False
    assert station.penalize_year is True
    assert station.penalize_artist is True


def test_station_identity_is_optional_and_normalised(tmp_path):
    path = tmp_path / "stations.json"
    path.write_text(
        '{"stations": [{"id": "alt", "name": "Alt",'
        ' "tagline": "  Leftfield guitar music  ",'
        ' "tags": " Indie, indie, post punk ",'
        ' "language": " en ", "country": "uy", "logo": "logos/abc.png"}]}',
        encoding="utf-8",
    )
    station = config.load_stations(path)[0]

    assert station.tagline == "Leftfield guitar music"
    assert station.tags == ("Indie", "post punk")
    assert station.advertised_genres == ("Indie", "post punk")
    assert station.language == "en"
    assert station.country == "UY"
    assert station.logo == "logos/abc.png"


def test_a_tag_line_falls_back_to_the_genre_rule(tmp_path):
    path = tmp_path / "stations.json"
    path.write_text(
        '{"stations": [{"id": "alt", "name": "Alt",'
        ' "include_genres": ["Jazz", "Soul"]}]}',
        encoding="utf-8",
    )

    assert config.load_stations(path)[0].advertised_genres == ("Jazz", "Soul")

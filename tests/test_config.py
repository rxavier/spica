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


def test_the_include_genre_rule_is_not_advertised(tmp_path):
    path = tmp_path / "stations.json"
    path.write_text(
        '{"stations": [{"id": "alt", "name": "Alt",'
        ' "include_genres": ["Jazz", "Soul"]}]}',
        encoding="utf-8",
    )

    assert config.load_stations(path)[0].advertised_genres == ()


def test_no_includes_is_the_whole_library_sentinel(tmp_path):
    path = tmp_path / "stations.json"
    path.write_text('{"stations": [{"id": "x", "name": "X"}]}', encoding="utf-8")
    assert config.load_stations(path)[0].has_includes is False


def test_the_lineup_lists_load_and_the_old_rule_keys_are_ignored(tmp_path):
    path = tmp_path / "stations.json"
    path.write_text(
        '{"stations": [{"id": "x", "name": "X",'
        ' "include_artists": ["Band"], "exclude_albums": ["al-1"],'
        ' "include_tracks": ["t-1"], "include_genres": ["Rock"],'
        ' "year_from": 1990}]}',
        encoding="utf-8")
    station = config.load_stations(path)[0]
    assert station.include_artists == ("Band",)
    assert station.exclude_albums == ("al-1",)
    assert station.include_tracks == ("t-1",)
    assert station.has_includes is True
    assert station.advertised_genres == (), "an old genre rule is not advertised"
    assert not hasattr(station, "genres")
    assert station.year_from == 1990, "year is a station cut now, not an ignored key"

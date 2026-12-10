"""The station shape: windows scale with the station, not with a fixed count."""

from __future__ import annotations

from spica.picker import shape


def _rows(tracks: int, artists: int, years: list[int], albums: int | None = None):
    return [
        {
            "id": f"t{i}",
            "album_artist": f"A{i % artists}",
            "artist": f"A{i % artists}",
            "album_id": f"al{i % (albums or max(1, tracks // 10))}",
            "year": years[i % len(years)],
            "mbz_year": 0,
        }
        for i in range(tracks)
    ]


def test_a_small_station_gets_the_floors():
    station_shape = shape.of(_rows(20, 4, [2020, 2021, 2022, 2023, 2024]))

    assert station_shape.tracks == 20
    assert station_shape.artists == 4
    assert station_shape.artist_window == 12
    assert station_shape.track_window == 48
    assert station_shape.repeat_window == station_shape.track_window
    assert station_shape.half_life == 15
    assert station_shape.track_repeat_window == 96
    assert station_shape.track_half_life == 29
    assert station_shape.escape_short == 1
    assert station_shape.escape_long == 3
    assert station_shape.escape_radius == 2
    assert station_shape.escape_cooldown == 6


def test_a_large_station_scales_up():
    years = list(range(1960, 2027))
    station_shape = shape.of(_rows(5000, 1000, years))

    assert station_shape.artist_window == 32
    assert station_shape.track_window == 71
    assert station_shape.repeat_window == 71
    assert station_shape.half_life == 22
    assert station_shape.track_repeat_window == 142
    assert station_shape.track_half_life == 43
    assert station_shape.escape_short == 2
    assert station_shape.escape_long == 6
    assert station_shape.escape_radius == 10
    assert station_shape.escape_cooldown == 12


def test_the_effective_year_prefers_musicbrainz():
    rows = [
        {"id": "a", "album_artist": "A", "artist": "A", "album_id": "x",
         "year": 2020, "mbz_year": 1990},
        {"id": "b", "album_artist": "B", "artist": "B", "album_id": "y",
         "year": 2020, "mbz_year": 0},
    ]
    station_shape = shape.of(rows)

    assert station_shape.years == 2
    assert station_shape.span == 30


def test_an_empty_station_does_not_divide_by_zero():
    station_shape = shape.of([])

    assert station_shape.artist_window == 12
    assert station_shape.track_window == 48
    assert station_shape.repeat_window == 48
    assert station_shape.half_life == 15
    assert station_shape.track_repeat_window == 96
    assert station_shape.track_half_life == 29
    assert station_shape.escape_short == 2
    assert station_shape.escape_long == 6
    assert station_shape.escape_radius == 10

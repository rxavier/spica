"""The hard year escape: trigger, hold, cooldown and fallback."""

from __future__ import annotations

import pytest

from spica import config, mixer, navidrome
from spica.picker import memory, penalties, year_escape
from spica.picker.library import Library
from tests.factories import insert_track


@pytest.fixture()
def lib(tmp_path, monkeypatch, station):
    monkeypatch.setattr(config, "ANALYSIS", True)
    monkeypatch.setattr(mixer, "queued_ids", lambda st: [])
    conn = navidrome.connect(tmp_path / "index.db")
    for i in range(30):
        year = 2000 + (i % 4) if i < 8 else 2020
        insert_track(
            conn, id=f"t{i:02d}", uri=f"http://navidrome/{i}",
            title=f"Track {i}", artist=f"A{i:02d}", album_artist=f"A{i:02d}",
            album=f"Album {i}", album_id=f"al{i:02d}", track_no=1,
            year=year, mbz_year=0, genre="Rock", duration=200, fetched_at=1000 - i,
        )
    return Library(conn)


def _history(ids):
    return [{"id": track_id, "artist": f"Played {track_id}",
             "title": f"Played {track_id}"} for track_id in ids]


def test_a_tight_era_is_left_and_held_for_two_picks(lib, station):
    recent = memory.read_recent(station, history=_history([f"t{i:02d}" for i in range(8)]),
                                queued=[])
    rows = lib.station_rows(station)
    year_escape.reset(station.id)

    out = year_escape.apply(lib, station, rows, recent)
    state = year_escape.state(station.id)
    center = state.center
    assert center == pytest.approx(2002.0)
    assert state.last_escape == 0
    assert state.until == 2
    assert state.fired is True
    assert out and all(abs(penalties.effective_year(row) - center) > 10
                       for row in out)

    # The second pick is still inside the hold window.
    out2 = year_escape.apply(lib, station, rows, recent)
    assert out2 and all(abs(penalties.effective_year(row) - center) > 10
                        for row in out2)
    assert state.fired is False

    # The third pick is past the hold and inside the cooldown: no new ban.
    out3 = year_escape.apply(lib, station, rows, recent)
    assert len(out3) == len(rows)
    assert state.fired is False


def test_a_wide_era_does_not_trigger(lib, station):
    recent = memory.read_recent(
        station, history=_history([f"t{i:02d}" for i in range(8)]), queued=[])
    # Widen the history in place; the fixture has t00-t03 in 2000-2003.
    with lib.conn:
        lib.conn.execute("UPDATE tracks SET year = 1980 WHERE id = 't00'")
        lib.conn.execute("UPDATE tracks SET year = 2020 WHERE id = 't07'")
    rows = lib.station_rows(station)
    year_escape.reset(station.id)
    out = year_escape.apply(lib, station, rows, recent)
    assert len(out) == len(rows)
    assert year_escape.state(station.id).fired is False


def test_unknown_years_are_not_an_escape_while_known_outsiders_exist(lib, station):
    recent = memory.read_recent(station, history=_history([f"t{i:02d}" for i in range(8)]),
                                queued=[])
    with lib.conn:
        lib.conn.execute("UPDATE tracks SET year = 0 WHERE id IN (%s)"
                         % ",".join("?" * 12),
                         [f"t{i:02d}" for i in range(8, 20)])
        lib.conn.execute("UPDATE tracks SET year = 2020 WHERE id IN (%s)"
                         % ",".join("?" * 10),
                         [f"t{i:02d}" for i in range(20, 30)])
    rows = lib.station_rows(station)
    year_escape.reset(station.id)
    out = year_escape.apply(lib, station, rows, recent)
    assert out
    assert all(penalties.effective_year(row) > 0 for row in out)
    assert all(penalties.effective_year(row) == 2020 for row in out)


def test_unknown_years_are_admitted_only_as_the_last_resort(lib, station):
    recent = memory.read_recent(station, history=_history([f"t{i:02d}" for i in range(8)]),
                                queued=[])
    with lib.conn:
        lib.conn.execute("UPDATE tracks SET year = 0 WHERE id >= 't08'")
    rows = lib.station_rows(station)
    year_escape.reset(station.id)
    out = year_escape.apply(lib, station, rows, recent)
    assert out
    assert all(penalties.effective_year(row) == 0 for row in out)


def test_four_known_years_in_the_last_six_are_enough(lib, station):
    with lib.conn:
        lib.conn.execute("UPDATE tracks SET year = 0 WHERE id IN ('t00', 't01')")
        lib.conn.execute("UPDATE tracks SET year = 2020 WHERE id IN ('t02', 't03')")
        lib.conn.execute("UPDATE tracks SET year = 2021 WHERE id IN ('t04', 't05')")
        lib.conn.execute(
            "UPDATE tracks SET year = 1980 WHERE id BETWEEN 't10' AND 't29'")
    recent = memory.read_recent(
        station, history=_history([f"t{i:02d}" for i in range(6)]), queued=[])
    rows = lib.station_rows(station)
    year_escape.reset(station.id)

    out = year_escape.apply(lib, station, rows, recent)

    assert year_escape.fired(station.id) is True
    assert out and all(abs(penalties.effective_year(row) - 2020.5) > 10
                       for row in out)


def test_three_consecutive_same_year_trigger(lib, station):
    with lib.conn:
        lib.conn.execute(
            "UPDATE tracks SET year = 0 WHERE id IN ('t00', 't01', 't02')")
        lib.conn.execute(
            "UPDATE tracks SET year = 2020 WHERE id IN ('t03', 't04', 't05')")
        lib.conn.execute(
            "UPDATE tracks SET year = 1980 WHERE id BETWEEN 't10' AND 't29'")
    recent = memory.read_recent(
        station, history=_history([f"t{i:02d}" for i in range(6)]), queued=[])
    rows = lib.station_rows(station)
    year_escape.reset(station.id)

    out = year_escape.apply(lib, station, rows, recent)

    assert year_escape.fired(station.id) is True
    assert out


def test_four_picks_within_two_years_trigger(lib, station):
    with lib.conn:
        lib.conn.execute("UPDATE tracks SET year = 1980 WHERE id IN ('t00', 't01')")
        lib.conn.execute("UPDATE tracks SET year = 2020 WHERE id = 't02'")
        lib.conn.execute("UPDATE tracks SET year = 2021 WHERE id = 't03'")
        lib.conn.execute("UPDATE tracks SET year = 2022 WHERE id = 't04'")
        lib.conn.execute("UPDATE tracks SET year = 2022 WHERE id = 't05'")
        lib.conn.execute(
            "UPDATE tracks SET year = 1980 WHERE id BETWEEN 't10' AND 't29'")
    recent = memory.read_recent(
        station, history=_history([f"t{i:02d}" for i in range(6)]), queued=[])
    rows = lib.station_rows(station)
    year_escape.reset(station.id)

    out = year_escape.apply(lib, station, rows, recent)

    assert year_escape.fired(station.id) is True
    assert out and all(abs(penalties.effective_year(row) - 2021.5) > 10
                       for row in out)


def test_four_picks_spanning_three_years_do_not_trigger_at_four(lib, station):
    with lib.conn:
        lib.conn.execute("UPDATE tracks SET year = 1980 WHERE id IN ('t00', 't01')")
        lib.conn.execute("UPDATE tracks SET year = 2020 WHERE id = 't02'")
        lib.conn.execute("UPDATE tracks SET year = 2021 WHERE id = 't03'")
        lib.conn.execute("UPDATE tracks SET year = 2022 WHERE id = 't04'")
        lib.conn.execute("UPDATE tracks SET year = 2023 WHERE id = 't05'")
    recent = memory.read_recent(
        station, history=_history([f"t{i:02d}" for i in range(6)]), queued=[])
    rows = lib.station_rows(station)
    year_escape.reset(station.id)

    out = year_escape.apply(lib, station, rows, recent)

    assert year_escape.fired(station.id) is False
    assert len(out) == len(rows)


def test_three_picks_a_year_apart_do_not_trigger(lib, station):
    with lib.conn:
        lib.conn.execute("UPDATE tracks SET year = 1980 WHERE id IN ('t00', 't01')")
        lib.conn.execute("UPDATE tracks SET year = 1980 WHERE id = 't02'")
        lib.conn.execute("UPDATE tracks SET year = 2020 WHERE id = 't03'")
        lib.conn.execute("UPDATE tracks SET year = 2021 WHERE id = 't04'")
        lib.conn.execute("UPDATE tracks SET year = 2020 WHERE id = 't05'")
    recent = memory.read_recent(
        station, history=_history([f"t{i:02d}" for i in range(6)]), queued=[])
    rows = lib.station_rows(station)
    year_escape.reset(station.id)

    out = year_escape.apply(lib, station, rows, recent)

    assert year_escape.fired(station.id) is False
    assert len(out) == len(rows)

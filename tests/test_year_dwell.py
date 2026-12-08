"""The hard year-dwell escape: trigger, hold, cooldown and fallback."""

from __future__ import annotations

import pytest

from spica import config, mixer, navidrome
from spica.picker import memory, penalties, year_dwell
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
    year_dwell.reset(station.id)

    out = year_dwell.apply(lib, station, rows, recent)
    state = year_dwell.state(station.id)
    center = state.center
    assert center == pytest.approx(2001.5)
    assert state.last_escape == 0
    assert state.until == 2
    assert out and all(abs(penalties.effective_year(row) - center) > 10
                       for row in out)

    # The second pick is still inside the hold window.
    out2 = year_dwell.apply(lib, station, rows, recent)
    assert out2 and all(abs(penalties.effective_year(row) - center) > 10
                        for row in out2)

    # The third pick is past the hold and inside the cooldown: no new ban.
    out3 = year_dwell.apply(lib, station, rows, recent)
    assert len(out3) == len(rows)


def test_a_wide_era_does_not_trigger(lib, station):
    recent = memory.read_recent(
        station, history=_history([f"t{i:02d}" for i in range(8)]), queued=[])
    # Widen the history in place; the fixture has t00-t03 in 2000-2003.
    with lib.conn:
        lib.conn.execute("UPDATE tracks SET year = 1980 WHERE id = 't00'")
        lib.conn.execute("UPDATE tracks SET year = 2020 WHERE id = 't07'")
    rows = lib.station_rows(station)
    year_dwell.reset(station.id)
    out = year_dwell.apply(lib, station, rows, recent)
    assert len(out) == len(rows)
    assert year_dwell.state(station.id).last_escape < 0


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
    year_dwell.reset(station.id)
    out = year_dwell.apply(lib, station, rows, recent)
    assert out
    assert all(penalties.effective_year(row) > 0 for row in out)
    assert all(penalties.effective_year(row) == 2020 for row in out)


def test_unknown_years_are_admitted_only_as_the_last_resort(lib, station):
    recent = memory.read_recent(station, history=_history([f"t{i:02d}" for i in range(8)]),
                                queued=[])
    with lib.conn:
        lib.conn.execute("UPDATE tracks SET year = 0 WHERE id >= 't08'")
    rows = lib.station_rows(station)
    year_dwell.reset(station.id)
    out = year_dwell.apply(lib, station, rows, recent)
    assert out
    assert all(penalties.effective_year(row) == 0 for row in out)

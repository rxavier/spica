"""First-release years: the units, the cache, the gate, and the re-embed handoff.

A year is the ranker's input, so analysis must not run ahead of it. These tests pin
the three pieces that make that true: one lookup per release (not per track), a miss
that is remembered, and an analysis work list that skips whatever is still waiting.
"""

from __future__ import annotations

import time
from types import SimpleNamespace

import numpy as np
import pytest

from spica import config, enrich, features, navidrome, ranker, worker, years
from spica.features import Feature
from spica.queries import enrichment as enrich_queries
from spica_analyzer import pipeline
from tests.factories import insert_track


@pytest.fixture()
def index(station, tmp_path):
    conn = navidrome.connect(tmp_path / "index.db")
    for i in range(3):
        insert_track(
            conn, id=f"a{i}", uri=f"http://navidrome/a{i}.flac", title=f"Song {i}",
            artist="Band", album_artist="Band", album="Record",
            album_id="al-1", mbz_album="rel-1", year=0, fetched_at=10,
        )
    # A compilation: the album's year is not the song's, so this goes per recording.
    insert_track(
        conn, id="c0", uri="http://navidrome/c0.flac", title="Guest Song",
        artist="Guest", album_artist="Various Artists", album="Mix",
        mbz_recording="rec-1", year=0, fetched_at=9,
    )
    # No MusicBrainz ids, but names to search with.
    insert_track(
        conn, id="b0", uri="http://navidrome/b0.flac", title="Other Song",
        artist="Other", album_artist="Other", album="Other Record",
        year=0, fetched_at=8,
    )
    # Nothing to search with.
    insert_track(
        conn, id="z0", uri="http://navidrome/z0.flac", title="", artist="",
        album="", year=0, fetched_at=7,
    )
    yield conn
    conn.close()


@pytest.fixture()
def store(tmp_path):
    conn = features.connect(tmp_path / "analysis.db", create=True)
    features.register_dimensions(conn, [f"low.{i}" for i in range(4)],
                                 [f"vec.{i}" for i in range(3)])
    yield conn
    conn.close()


def _silence(monkeypatch, *, release=("", 0), recording=0, search=("", 0)):
    monkeypatch.setattr(enrich, "mb_release_year", lambda mbid: release)
    monkeypatch.setattr(enrich, "mb_recording_year", lambda mbid: recording)
    monkeypatch.setattr(enrich, "mb_search_release_year", lambda artist, album: search)


def test_a_release_is_one_unit_and_a_compilation_is_per_recording(index):
    units = {unit.key: unit for unit in years.units(index)}
    assert set(units) == {
        "release:rel-1",
        "recording:rec-1",
        "release-name:other|other record",
        "track:z0",
    }
    assert len(units["release:rel-1"].track_ids) == 3
    assert units["release:rel-1"].kind == "release"
    assert units["recording:rec-1"].kind == "recording"


def test_the_release_year_fills_every_track_on_the_album(index, monkeypatch):
    _silence(monkeypatch, release=("rg-1", 1994), recording=1991, search=("rg-2", 2003))
    result = worker.run_years(index, 1, log=lambda *a: None)
    assert result["tracks"] == 5 and result["filled"] == 3
    rows = {row["id"]: row["mbz_year"] for row in index.execute(
        "SELECT id, mbz_year FROM tracks")}
    assert rows["a0"] == rows["a1"] == rows["a2"] == 1994
    assert rows["c0"] == 1991
    assert rows["b0"] == 2003
    assert rows["z0"] == 0, "nothing to search with leaves the fallback alone"


def test_a_miss_is_cached_and_not_asked_again(index, monkeypatch):
    asked: list[str] = []

    def empty(mbid):
        asked.append(mbid)
        return "", 0

    monkeypatch.setattr(enrich, "mb_release_year", empty)
    monkeypatch.setattr(enrich, "mb_recording_year", lambda mbid: 0)
    monkeypatch.setattr(enrich, "mb_search_release_year", lambda a, b: ("", 0))

    worker.run_years(index, 1, log=lambda *a: None)
    assert worker.missing_years(index) == 0

    worker.run_years(index, 1, log=lambda *a: None)
    assert asked == ["rel-1"]


def test_a_failed_lookup_is_not_cached(index, monkeypatch):
    _silence(monkeypatch, release=None, recording=None, search=None)

    result = worker.run_years(index, 1, log=lambda *a: None)

    assert result["failed"] == 3
    assert result["remaining"] == 3, "the dead end is checked; the failures are not"
    assert worker.missing_years(index) == 3


def test_a_partial_years_failure_keeps_the_slice_going(index, monkeypatch):
    monkeypatch.setattr(enrich, "mb_release_year", lambda mbid: ("rg-1", 1994))
    monkeypatch.setattr(enrich, "mb_recording_year", lambda mbid: None)
    monkeypatch.setattr(enrich, "mb_search_release_year",
                        lambda artist, album: ("rg-2", 2003))

    result = worker.run_years(index, 1, log=lambda *a: None)

    assert result["failed"] == 1
    assert result["remaining"] == 1, "the failed recording is the only unit left"
    assert worker.missing_years(index) == 1


def test_a_provider_outage_fails_the_years_slice(index, monkeypatch):
    with index:
        for i in range(12):
            insert_track(
                index, id=f"x{i}", uri=f"http://navidrome/x{i}.flac",
                title=f"Song {i}", artist=f"Artist {i}", album=f"Album {i}",
                year=0, fetched_at=1,
            )
    _silence(monkeypatch, release=None, recording=None, search=None)

    with pytest.raises(RuntimeError):
        worker.run_years(index, 1, log=lambda *a: None)


def test_a_years_slice_leaves_the_rest_queued(index, monkeypatch):
    """One slice must unlock some years without waiting for the whole library."""
    monkeypatch.setattr(config, "YEARS_SLICE", 1)
    _silence(monkeypatch, release=("rg-1", 1994), recording=1991,
             search=("rg-2", 2003))

    result = worker.run_years(index, 1, log=lambda *a: None)

    assert result["units"] == 1
    assert result["tracks"] == 3, "the largest unit is the whole album"
    assert result["remaining"] == 3
    assert worker.missing_years(index) == 3


def test_pending_years_are_the_analysis_work_list(index):
    assert years.status(index)["pending"] == 4
    assert years.pending_track_ids(index) == {"a0", "a1", "a2", "c0", "b0", "z0"}


def test_a_checked_year_leaves_no_pending_units(index, monkeypatch):
    _silence(monkeypatch)
    worker.run_years(index, 1, log=lambda *a: None)
    status = years.status(index)
    assert status["pending"] == 0
    assert status["unknown"] == 6, "the album year is absent here, so every year is unknown"


def test_the_analysis_work_list_skips_tracks_waiting_for_a_year(index, store):
    skip = years.pending_track_ids(index)
    assert features.todo(index, store, skip=skip) == []

    with index:
        enrich_queries.remember_year(index, "release:rel-1", "rg-1", 1994, int(time.time()))
    ready = {row["id"] for row in features.todo(index, store, skip=years.pending_track_ids(index))}
    assert ready == {"a0", "a1", "a2"}


def test_sync_years_moves_the_feature_year(index, store):
    features.save(store, Feature(track_id="a0", lowlevel=np.zeros(4, np.float32),
            vectors=np.zeros(3, np.float32),
                                 year=1990))
    with index:
        index.execute("UPDATE tracks SET mbz_year = 1994 WHERE id = 'a0'")
    assert features.sync_years(index, store) == 1
    assert features.get(store, "a0").year == 1994
    assert features.sync_years(index, store) == 0, "a second pass has nothing to move"


def test_the_reembed_job_syncs_and_rebuilds(index, store, monkeypatch, tmp_path):
    features.save(store, Feature(track_id="a0", lowlevel=np.zeros(4, np.float32),
            vectors=np.zeros(3, np.float32),
                                 year=1990))
    with index:
        index.execute("UPDATE tracks SET mbz_year = 1994 WHERE id = 'a0'")

    monkeypatch.setattr(ranker, "fetch", lambda *a, **k: tmp_path / "model")
    monkeypatch.setattr(ranker, "Ranker",
                        SimpleNamespace(load=lambda path: object()))
    monkeypatch.setattr(ranker, "model_id", lambda path: "model-1")
    monkeypatch.setattr(pipeline, "embed_pending", lambda s, r, m, **k: 7)

    result = worker.run_reembed(index, 1, log=lambda *a: None)
    assert result == {"updated": 1, "embedded": 7, "remaining": 1}
    assert features.get(store, "a0").year == 1994


def test_a_partial_failure_returns_so_the_next_slice_retries_it(index, monkeypatch):
    asked: list[str] = []

    def release(mbid):
        asked.append(mbid)
        return None if mbid == "rel-1" else ("rg-2", 1999)

    monkeypatch.setattr(enrich, "mb_release_year", release)
    monkeypatch.setattr(enrich, "mb_recording_year", lambda mbid: 1991)
    monkeypatch.setattr(enrich, "mb_search_release_year", lambda a, b: ("rg-3", 2003))

    result = worker.run_years(index, 1, log=lambda *a: None)

    assert result["failed"] == 1
    assert result["remaining"] == 1, "the failures stay pending"
    assert worker.missing_years(index) == 1
    assert index.execute("SELECT mbz_year FROM tracks WHERE id = 'c0'").fetchone()[0] == 1991

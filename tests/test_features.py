"""The feature store: roundtrip, versioning, coverage, work lists and embeddings."""

from __future__ import annotations

import sqlite3

import numpy as np
import pytest

from spica import features, navidrome
from spica.features import Feature, FeatureError
from spica.queries import features as feature_queries
from tests.factories import insert_track

LOW = [f"low.{i}" for i in range(4)]
VEC = [f"vec.{i}" for i in range(3)]


@pytest.fixture()
def store(tmp_path):
    conn = features.connect(tmp_path / "analysis.db", create=True)
    features.register_dimensions(conn, LOW, VEC)
    yield conn
    conn.close()


def _index(tmp_path):
    conn = navidrome.connect(tmp_path / "index.db")
    insert_track(conn, id="a", uri="http://navidrome/a.flac", title="A",
                 artist="Band", album_artist="Band", duration=200, fetched_at=10)
    insert_track(conn, id="b", uri="", title="B", artist="Gone", duration=200,
                 fetched_at=30)
    insert_track(conn, id="c", uri="http://navidrome/c.flac", title="C",
                 artist="Other", album_artist="Other", duration=180, fetched_at=20)
    return conn


def _feature(track_id="a", *, year=1998, md5="", version=features.FEATURE_VERSION):
    return Feature(track_id=track_id,
                   lowlevel=np.arange(4, dtype=np.float32) + 0.5,
                   vectors=np.arange(3, dtype=np.float32) + 1.5,
                   year=year, md5=md5, version=version, replay_gain=-6.5)


def test_feature_roundtrip(store):
    features.save(store, _feature(md5="abc"))
    got = features.get(store, "a")
    assert got is not None
    assert got.md5 == "abc" and got.year == 1998
    assert got.replay_gain == -6.5
    assert np.array_equal(got.lowlevel, np.arange(4, dtype=np.float32) + 0.5)
    assert np.array_equal(got.vectors, np.arange(3, dtype=np.float32) + 1.5)
    assert features.get(store, "missing") is None


def test_vectors_are_selected_in_the_models_order(store):
    features.save(store, _feature())
    got = features.get(store, "a")
    picked = features.select_vectors(store, got, ["vec.2", "vec.0"])
    assert np.array_equal(picked, np.array([3.5, 1.5], dtype=np.float32))


def test_save_rejects_a_wrong_vector_width(store):
    bad = Feature(track_id="a", lowlevel=np.zeros(4, np.float32),
                  vectors=np.zeros(2, np.float32))
    with pytest.raises(FeatureError):
        features.save(store, bad)


def test_dimensions_are_stable_and_a_change_is_rejected(store):
    assert features.dimensions(store) == LOW
    with pytest.raises(FeatureError):
        features.register_dimensions(store, ["other"] * 4)
    with pytest.raises(FeatureError):
        features.register_dimensions(store, ["x", "x", "y", "z"])


def test_save_rejects_a_wrong_width(store):
    bad = Feature(track_id="a", lowlevel=np.zeros(3, np.float32),
                  vectors=np.zeros(3, np.float32))
    with pytest.raises(FeatureError):
        features.save(store, bad)


def test_md5_lookup_is_version_scoped(store):
    features.save(store, _feature(md5="deadbeef"))
    assert features.find_md5(store, "deadbeef").track_id == "a"
    assert features.find_md5(store, "deadbeef", version="other") is None
    assert features.find_md5(store, "") is None


def test_coverage_counts_playable_tracks_only(store, tmp_path):
    index = _index(tmp_path)
    features.save(store, _feature("a"))
    features.save(store, _feature("b"))            # not playable
    features.save(store, _feature("c", version="old"))
    assert features.coverage(index, store) == {
        "known": 1, "total": 2, "remaining": 1, "percent": 50.0}


def test_todo_is_playable_newest_first(store, tmp_path):
    index = _index(tmp_path)
    features.save(store, _feature("a"))
    todo = features.todo(index, store)
    assert [row["id"] for row in todo] == ["c"]
    assert features.todo(index, store, limit=0) == []


def test_todo_excludes_skipped_audio(store, tmp_path):
    index = _index(tmp_path)
    features.save(store, _feature("a"))
    features.save_skip(store, "c", "completely silent")
    assert features.todo(index, store) == []
    from spica.queries import features as feature_queries
    assert feature_queries.skip_ids(store, features.FEATURE_VERSION) == {"c"}
    assert feature_queries.skip_ids(store, "old") == set()


def test_embeddings_roundtrip_and_model_scope(store):
    vectors = [np.array([1, 2, 3], np.float16), np.array([4, 5, 6], np.float16)]
    features.save_embedding(store, "a", vectors[0], "model-1", year=1998)
    features.save_embedding(store, "c", vectors[1], "model-1", year=2001)
    features.save_embedding(store, "b", np.array([7, 8, 9], np.float16), "model-2")
    loaded = features.embeddings(store, "model-1")
    assert loaded.ids == ("a", "c")
    assert loaded.rows == {"a": 0, "c": 1}
    assert loaded.vectors.dtype == np.float16
    assert np.array_equal(loaded.vectors[1], vectors[1])
    assert "b" not in loaded
    assert len(features.embeddings(store, "missing")) == 0


def test_embedding_width_mismatch_is_reported(store):
    features.save_embedding(store, "a", np.zeros(2, np.float16), "model-1")
    features.save_embedding(store, "b", np.zeros(3, np.float16), "model-1")
    with pytest.raises(FeatureError):
        features.embeddings(store, "model-1")


def test_embedding_todo_reacts_to_year_and_model(store):
    features.save(store, _feature("a", year=1998))
    features.save(store, _feature("c", year=2001))
    features.save_embedding(store, "a", np.zeros(3, np.float16), "model-1", year=1998)
    features.save_embedding(store, "c", np.zeros(3, np.float16), "model-1", year=1999)
    todo = features.embedding_todo(store, "model-1")
    assert [row["track_id"] for row in todo] == ["c"]
    todo = features.embedding_todo(store, "model-2")
    assert {row["track_id"] for row in todo} == {"a", "c"}
    assert features.embedding_todo(store, "model-1", version="old") == []


def test_forget_removes_features_and_embedding(store):
    features.save(store, _feature("a"))
    features.save_embedding(store, "a", np.zeros(3, np.float16), "model-1")
    feature_queries.delete_tracks(store, ["a"])
    assert features.get(store, "a") is None
    assert len(features.embeddings(store, "model-1")) == 0


def test_prune_drops_features_for_tracks_that_left_the_library(
    store, tmp_path, monkeypatch,
):
    monkeypatch.setattr(features, "PRUNE_KEEP", 0.0)
    index = _index(tmp_path)
    for track_id in ("a", "b", "c"):
        features.save(store, _feature(track_id))

    assert features.prune(index, store) == 1, "b has no uri, so it is not playable"
    assert features.get(store, "b") is None
    assert features.get(store, "a") is not None
    assert features.get(store, "c") is not None


def test_prune_also_drops_old_versions_and_skips(store, tmp_path, monkeypatch):
    monkeypatch.setattr(features, "PRUNE_KEEP", 0.0)
    index = _index(tmp_path)
    features.save(store, _feature("a"))
    features.save(store, _feature("b", version="old"))
    features.save_skip(store, "removed", "silent")

    assert features.prune(index, store) == 2, "b left on an old version; removed only has a skip"
    assert feature_queries.stored_ids(store) == {"a"}


def test_prune_does_not_create_a_store(tmp_path):
    index = _index(tmp_path)
    assert features.prune_library(index) == 0
    assert not (tmp_path / "analysis.db").exists()


def test_prune_refuses_an_index_with_different_ids(store, tmp_path):
    """Same count, different library: an id change must not delete the store."""
    index = navidrome.connect(tmp_path / "index.db")
    for track_id in ("a", "b", "c"):
        features.save(store, _feature(track_id))
    for track_id in ("x", "y", "z"):
        insert_track(index, id=track_id, uri=f"http://navidrome/{track_id}.flac",
                     title=track_id, artist="Band", duration=200, fetched_at=10)

    assert features.prune(index, store) == 0
    assert feature_queries.stored_ids(store) == {"a", "b", "c"}


def test_prune_refuses_an_empty_index_even_for_a_tiny_store(store, tmp_path):
    index = navidrome.connect(tmp_path / "index.db")
    features.save(store, _feature("a"))

    assert features.prune(index, store) == 0
    assert feature_queries.stored_ids(store) == {"a"}


def _ten_with_one_gone(store, tmp_path):
    """Nine playable tracks and one unplayable, so the 90% guard lets a prune run."""
    index = navidrome.connect(tmp_path / "index.db")
    for i in range(10):
        track_id = f"t{i}"
        insert_track(index, id=track_id,
                     uri="" if i == 9 else f"http://navidrome/{track_id}.flac",
                     title=track_id, artist="Band", duration=200, fetched_at=10)
        features.save(store, _feature(track_id))
    return index


def test_prune_keeps_a_backup_before_a_batch_delete(store, tmp_path, monkeypatch):
    monkeypatch.setattr(features, "PRUNE_BACKUP_MIN", 1)
    index = _ten_with_one_gone(store, tmp_path)

    assert features.prune(index, store) == 1
    backup = tmp_path / "analysis.db.bak"
    assert backup.exists()
    with sqlite3.connect(backup) as copy:
        assert copy.execute("select count(*) from track_features").fetchone()[0] == 10


def test_a_routine_prune_does_not_copy_the_store(store, tmp_path):
    index = _ten_with_one_gone(store, tmp_path)
    assert features.prune(index, store) == 1
    assert not (tmp_path / "analysis.db.bak").exists()


def test_a_failed_backup_skips_the_prune(store, tmp_path, monkeypatch):
    monkeypatch.setattr(features, "PRUNE_BACKUP_MIN", 1)
    index = _ten_with_one_gone(store, tmp_path)

    def broken(*args, **kwargs):
        raise sqlite3.OperationalError("disk full")

    monkeypatch.setattr(features.sqlite3, "connect", broken)
    assert features.prune(index, store, log=lambda *_: None) == 0
    assert feature_queries.stored_ids(store) == {f"t{i}" for i in range(10)}
    assert not (tmp_path / "analysis.db.bak.part").exists()


def test_prune_library_adds_the_schema_to_an_old_store(tmp_path, monkeypatch):
    from spica import config

    monkeypatch.setattr(config, "STATE_DIR", tmp_path)
    old = sqlite3.connect(tmp_path / "analysis.db")
    old.execute("CREATE TABLE track_analysis (track_id TEXT PRIMARY KEY)")
    old.commit()
    old.close()

    index = _index(tmp_path)
    assert features.prune_library(index, log=lambda *_: None) == 0
    with sqlite3.connect(tmp_path / "analysis.db") as check:
        tables = {row[0] for row in check.execute(
            "SELECT name FROM sqlite_master WHERE type = 'table'")}
    assert {"track_analysis", "track_features", "track_tags"} <= tables


def test_dims_cache_sees_a_recreated_store(tmp_path):
    path = tmp_path / "analysis.db"
    first = features.connect(path, create=True)
    features.register_dimensions(first, ["a", "b"])
    assert feature_queries.dims(first, features.LOW) == ["a", "b"]
    first.close()
    path.unlink()

    second = features.connect(path, create=True)
    try:
        assert feature_queries.dims(second, features.LOW) == []
        features.register_dimensions(second, ["c", "d"])
        assert feature_queries.dims(second, features.LOW) == ["c", "d"]
    finally:
        second.close()

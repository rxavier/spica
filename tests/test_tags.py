"""The tagger table: pending work, roundtrip and the instrumental cutoff."""

from __future__ import annotations

import numpy as np
import pytest

from spica import config, features, tags, tagger
from spica.queries import features as feature_queries
from spica.queries import tags as tag_queries
from spica.features import Feature

LOW = [f"low.{i}" for i in range(4)]
VEC = [f"vec.{i}" for i in range(3)]


@pytest.fixture(autouse=True)
def installed_tagger(tmp_path, monkeypatch):
    """The tag version derives from the artifact; tests need one on disk."""
    directory = tmp_path / "tagger"
    directory.mkdir()
    (directory / "config.json").write_text("{}")
    (directory / "model.safetensors").write_bytes(b"weights")
    monkeypatch.setattr(config, "TAGGER_DIR", directory)
    return directory


def version() -> str:
    return tags.current_version()


class FakeTagger:
    def select(self, lowlevel, dims, vectors=None, vector_dims=None):
        return np.asarray(lowlevel, dtype=np.float32)

    def score(self, matrix):
        out = np.full((len(matrix), len(tags.TARGETS)), 0.1, dtype=np.float32)
        out[:, tags.TARGET["instrumentalness"]] = 0.9
        return out


def _store(tmp_path):
    conn = features.connect(tmp_path / "analysis.db", create=True)
    features.register_dimensions(conn, LOW, VEC)
    return conn


def _feature(track_id):
    return Feature(track_id=track_id, lowlevel=np.arange(4, dtype=np.float32),
                   vectors=np.arange(3, dtype=np.float32))


def test_ensure_tags_every_feature_row(tmp_path):
    conn = _store(tmp_path)
    try:
        features.save(conn, _feature("a"))
        features.save(conn, _feature("b"))
        assert tag_queries.pending(conn, version()) == 2
        assert tags.ensure(conn, FakeTagger(), log=lambda *_: None) == 2
        assert tag_queries.pending(conn, version()) == 0
        row = tag_queries.for_track(conn, "a", version())
        assert row is not None and row[tags.TARGET["instrumentalness"]] == 0.9
        assert set(tag_queries.by_track(conn, version())) == {"a", "b"}
        assert tags.instrumental(row)
    finally:
        conn.close()


class VectorTagger(FakeTagger):
    def __init__(self):
        self.vector_columns = ["vec.0", "vec.2"]
        self.seen = []

    def select(self, lowlevel, dims, vectors=None, vector_dims=None):
        vec = np.asarray(vectors, dtype=np.float32)
        self.seen.append((vec.copy(), list(vector_dims) if vector_dims else None))
        return np.concatenate([np.asarray(lowlevel, np.float32)[:2], vec[[0, 2]]])


def test_ensure_passes_the_vector_block(tmp_path):
    conn = _store(tmp_path)
    try:
        features.save(conn, _feature("a"))
        fake = VectorTagger()
        assert tags.ensure(conn, fake, log=lambda *_: None) == 1
        vec, dims = fake.seen[0]
        assert np.array_equal(vec, np.arange(3, dtype=np.float32))
        assert dims == VEC
    finally:
        conn.close()


def test_tagger_select_appends_vectors_in_config_order():
    cfg = {
        "feature_columns": ["a", "b"], "vector_columns": ["vec.1", "vec.0"],
        "targets": list(tagger.TARGETS),
        "feature_mean": [0.0, 0.0], "feature_std": [1.0, 1.0],
        "vector_mean": [0.0, 0.0], "vector_std": [1.0, 1.0],
        "target_mean": [0.0] * 9, "target_std": [1.0] * 9,
    }
    t = tagger.Tagger(cfg, {})
    out = t.select(np.array([10, 20], dtype=np.float32), ["ll_a", "ll_b", "ll_c"],
                   np.array([1, 2], dtype=np.float32), ["vec.0", "vec.1"])
    assert out.tolist() == [10.0, 20.0, 2.0, 1.0]
    with pytest.raises(ValueError):
        t.select(np.array([10, 20], dtype=np.float32), ["ll_a", "ll_b"])


def test_tagger_config_requires_the_vector_block_when_it_declares_it():
    with pytest.raises(ValueError):
        tagger.Tagger({
            "schema": "tagger-2",
            "feature_columns": ["a"], "targets": list(tagger.TARGETS),
            "feature_mean": [0.0], "feature_std": [1.0],
            "target_mean": [0.0] * 9, "target_std": [1.0] * 9,
        }, {})


def test_ensure_is_idempotent(tmp_path):
    conn = _store(tmp_path)
    try:
        features.save(conn, _feature("a"))
        assert tags.ensure(conn, FakeTagger(), log=lambda *_: None) == 1
        assert tags.ensure(conn, FakeTagger(), log=lambda *_: None) == 0
    finally:
        conn.close()


def test_instrumental_cutoff_is_point_eight():
    values = np.zeros(len(tags.TARGETS), dtype=np.float32)
    values[tags.TARGET["instrumentalness"]] = 0.8
    assert tags.instrumental(values)
    values[tags.TARGET["instrumentalness"]] = 0.799
    assert not tags.instrumental(values)
    assert not tags.instrumental(None)


def test_forget_removes_tags(tmp_path):
    conn = _store(tmp_path)
    try:
        features.save(conn, _feature("a"))
        tags.ensure(conn, FakeTagger(), log=lambda *_: None)
        feature_queries.delete_tracks(conn, ["a"])
        assert tag_queries.for_track(conn, "a", version()) is None
    finally:
        conn.close()

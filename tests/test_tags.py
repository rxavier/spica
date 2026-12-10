"""The tagger table: pending work, roundtrip and the instrumental cutoff."""

from __future__ import annotations

import numpy as np

from spica import features, tags
from spica.queries import features as feature_queries
from spica.queries import tags as tag_queries
from spica.features import Feature

LOW = [f"low.{i}" for i in range(4)]
VEC = [f"vec.{i}" for i in range(3)]


class FakeTagger:
    def select(self, lowlevel, dims):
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
        assert tag_queries.pending(conn, tags.VERSION) == 2
        assert tags.ensure(conn, FakeTagger(), log=lambda *_: None) == 2
        assert tag_queries.pending(conn, tags.VERSION) == 0
        row = tag_queries.for_track(conn, "a", tags.VERSION)
        assert row is not None and row[tags.TARGET["instrumentalness"]] == 0.9
        assert set(tag_queries.by_track(conn, tags.VERSION)) == {"a", "b"}
        assert tags.instrumental(row)
    finally:
        conn.close()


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
        assert tag_queries.for_track(conn, "a", tags.VERSION) is None
    finally:
        conn.close()

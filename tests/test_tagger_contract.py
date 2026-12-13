"""Artifact contracts: the app refuses what it cannot score."""

from __future__ import annotations

import numpy as np
import pytest

from spica import models, tagger


def _config(**extra):
    config = {
        "feature_columns": ["a"],
        "targets": list(tagger.TARGETS),
        "feature_mean": [0.0],
        "feature_std": [1.0],
        "target_mean": [0.0] * len(tagger.TARGETS),
        "target_std": [1.0] * len(tagger.TARGETS),
    }
    config.update(extra)
    return config


def test_tagger_one_reads_only_the_scalar_block():
    model = tagger.Tagger(_config(), {})
    out = model.select(np.array([2.0], dtype=np.float32), ["ll_a"],
                       np.array([9.0], dtype=np.float32), ["v0"])
    assert out.tolist() == [2.0]


def test_tagger_two_requires_and_appends_the_vector_block():
    config = _config(vector_columns=["v0"], vector_mean=[0.0], vector_std=[1.0])
    model = tagger.Tagger(config, {})
    with pytest.raises(ValueError):
        model.select(np.array([2.0], dtype=np.float32), ["ll_a"])
    out = model.select(np.array([2.0], dtype=np.float32), ["ll_a"],
                       np.array([3.0], dtype=np.float32), ["v0"])
    assert out.tolist() == [2.0, 3.0]


def test_the_declared_schema_must_match_the_config_shape():
    with pytest.raises(ValueError):
        tagger.Tagger(_config(schema="tagger-1", vector_columns=["v0"],
                              vector_mean=[0.0], vector_std=[1.0]), {})
    with pytest.raises(ValueError):
        tagger.Tagger(_config(schema="tagger-2"), {})


def test_the_weights_width_must_match_the_columns():
    config = _config(vector_columns=["v0"], vector_mean=[0.0], vector_std=[1.0])
    weights = {"net.0.weight": np.zeros((4, 3), dtype=np.float32)}
    with pytest.raises(ValueError):
        tagger.Tagger(config, weights)
    tagger.Tagger(config, {"net.0.weight": np.zeros((4, 2), dtype=np.float32)})


def test_an_unknown_contract_is_refused():
    with pytest.raises(models.UnsupportedSchema):
        tagger.Tagger(_config(schema="tagger-9"), {})
    with pytest.raises(models.UnsupportedSchema):
        models.require_schema("ranker", {"schema": "ranker-9"})

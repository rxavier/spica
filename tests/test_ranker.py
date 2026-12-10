"""The numpy ranker: maths, shapes, masking, chunking, and a real-model parity check.

The parity test is skipped unless SPICA_RANKER_DIR points at a checkout of
``rxavier/spica-ranker`` and onnxruntime is installed, so the normal suite never
touches a model or the network.
"""

from __future__ import annotations

import math
import os
from pathlib import Path

import numpy as np
import pytest

from spica import ranker as ranker_module
from spica.ranker import NoContext, Ranker, RankerError

D = 256
LOW = 377
VEC = 133


def _weights(seed: int = 3) -> dict[str, np.ndarray]:
    """A small random model with the published shapes and stable layer norms."""
    rng = np.random.default_rng(seed)
    out: dict[str, np.ndarray] = {}

    def linear(name: str, rows: int, cols: int) -> None:
        out[name + ".weight"] = (rng.standard_normal((rows, cols)) * 0.05).astype(np.float32)
        out[name + ".bias"] = (rng.standard_normal(rows) * 0.02).astype(np.float32)

    def in_proj(name: str) -> None:
        out[name + ".in_proj_weight"] = (
            rng.standard_normal((3 * D, D)) * 0.05).astype(np.float32)
        out[name + ".in_proj_bias"] = (
            rng.standard_normal(3 * D) * 0.02).astype(np.float32)

    def norm(name: str) -> None:
        out[name + ".weight"] = np.ones(D, dtype=np.float32)
        out[name + ".bias"] = np.zeros(D, dtype=np.float32)

    linear("encoder.lowlevel_net.0", D, LOW)
    norm("encoder.lowlevel_net.3")
    linear("encoder.vectors_net.0", D, VEC)
    norm("encoder.vectors_net.3")
    linear("encoder.year_net.0", 16, 2)
    linear("encoder.proj.0", D, 2 * D + 16)
    norm("encoder.proj.1")
    out["pos_emb.weight"] = (rng.standard_normal((6, D)) * 0.02).astype(np.float32)
    for layer in range(2):
        prefix = f"ctx_enc.layers.{layer}"
        norm(prefix + ".norm1")
        in_proj(prefix + ".self_attn")
        linear(prefix + ".self_attn.out_proj", D, D)
        norm(prefix + ".norm2")
        linear(prefix + ".linear1", 512, D)
        linear(prefix + ".linear2", D, 512)
    norm("ctx_norm")
    in_proj("cross")
    linear("cross.out_proj", D, D)
    norm("cross_norm")
    linear("head.0", D, 3 * D)
    linear("head.3", 1, D)
    return out


def _config() -> dict:
    return {
        "model": {
            "d_model": D, "hidden": D, "ff": 512, "layers": 2, "nhead": 4,
            "dropout": 0.1, "year_dim": 16, "low_dim": LOW, "vector_dim": VEC,
            "n_ctx": 6,
        },
        "lowlevel_mean": np.zeros(LOW, dtype=np.float64).tolist(),
        "lowlevel_std": np.ones(LOW, dtype=np.float64).tolist(),
        "vector_mean": np.zeros(VEC, dtype=np.float64).tolist(),
        "vector_std": np.ones(VEC, dtype=np.float64).tolist(),
        "vector_columns": [f"v{i:03d}" for i in range(VEC)],
        "year_mean": 2000.0,
        "year_std": 15.0,
    }


@pytest.fixture()
def model() -> Ranker:
    return Ranker(_config(), _weights())


def test_gelu_matches_exact_erf():
    x = np.linspace(-8.0, 8.0, 2001, dtype=np.float32)
    exact = 0.5 * x * (1.0 + np.array([math.erf(v / math.sqrt(2.0)) for v in x]))
    assert np.max(np.abs(ranker_module._gelu(x) - exact)) < 1e-6


def test_encode_one_and_many(model):
    low = np.random.default_rng(1).standard_normal(LOW).astype(np.float32)
    one = model.encode(low, 1999, np.zeros(VEC, dtype=np.float32))
    assert one.shape == (1, D) and one.dtype == np.float32
    many = model.encode(np.stack([low] * 3), [1999, 0, 2004],
                        np.zeros((3, VEC), dtype=np.float32))
    assert many.shape == (3, D)
    assert np.all(np.isfinite(many))


def test_standardise_clips(model):
    mean = np.asarray(model.config["lowlevel_mean"], dtype=np.float32)
    std = np.asarray(model.config["lowlevel_std"], dtype=np.float32)
    raw = mean + 100 * std
    assert np.all(model.standardise(raw) == 10.0)
    assert np.all(model.standardise(mean - 100 * std) == -10.0)


def test_score_is_deterministic_and_shaped(model):
    rng = np.random.default_rng(2)
    context = rng.standard_normal((3, D)).astype(np.float32)
    candidates = rng.standard_normal((7, D)).astype(np.float32)
    a = model.score(context, candidates)
    b = model.score(context, candidates)
    assert a.shape == (7,)
    assert np.array_equal(a, b)


def test_only_the_newest_six_context_tracks_count(model):
    rng = np.random.default_rng(4)
    context = rng.standard_normal((7, D)).astype(np.float32)
    candidates = rng.standard_normal((5, D)).astype(np.float32)
    assert np.array_equal(model.score(context, candidates),
                          model.score(context[-6:], candidates))


def test_empty_context_raises(model):
    with pytest.raises(NoContext):
        model.score(np.zeros((0, D), dtype=np.float32),
                    np.zeros((2, D), dtype=np.float32))


def test_chunking_is_exact(model):
    rng = np.random.default_rng(5)
    context = rng.standard_normal((2, D)).astype(np.float32)
    candidates = rng.standard_normal((11, D)).astype(np.float32)
    whole = model.score(context, candidates, chunk=1000)
    chunked = model.score(context, candidates, chunk=3)
    # Chunking must not change the answer, but float32 accumulation over the
    # 528-wide projection differs at the last bits between a single pass and
    # several: ~1.5e-6 observed, not bit-identical.
    assert np.allclose(whole, chunked, atol=1e-5, rtol=0)


def test_float16_candidates_are_accepted(model):
    rng = np.random.default_rng(6)
    context = rng.standard_normal((4, D)).astype(np.float32)
    candidates = rng.standard_normal((9, D)).astype(np.float32)
    exact = model.score(context, candidates)
    half = model.score(context, candidates.astype(np.float16))
    assert np.allclose(exact, half, atol=5e-3, rtol=0)


def test_the_vector_block_changes_the_embedding(model):
    low = np.zeros(LOW, dtype=np.float32)
    year = np.array([2000], dtype=np.float32)
    zero = model.encode(low, year, np.zeros(VEC, dtype=np.float32))
    one = model.encode(low, year, np.ones(VEC, dtype=np.float32))
    assert not np.allclose(zero, one)


def test_a_wrong_vector_width_raises(model):
    with pytest.raises(ranker_module.RankerError):
        model.encode(np.zeros(LOW, dtype=np.float32), 2000,
                     np.zeros(VEC - 1, dtype=np.float32))


def test_vector_rows_must_match_lowlevel(model):
    with pytest.raises(ranker_module.RankerError):
        model.encode(np.zeros((2, LOW), dtype=np.float32), [2000, 2001],
                     np.zeros((1, VEC), dtype=np.float32))


def test_bad_shapes_raise(model):
    with pytest.raises(RankerError):
        model.score(np.zeros((1, 3), dtype=np.float32),
                    np.zeros((1, D), dtype=np.float32))
    with pytest.raises(RankerError):
        model.encode(np.zeros(LOW - 1, dtype=np.float32), 2000,
                     np.zeros(VEC, dtype=np.float32))


def test_model_id_covers_weights_and_preprocessing(tmp_path):
    (tmp_path / "config.json").write_text("{}")
    (tmp_path / "model.safetensors").write_bytes(b"one")
    first = ranker_module.model_id(tmp_path)
    assert len(first) == 16 and int(first, 16) >= 0
    assert ranker_module.model_id(tmp_path) == first
    (tmp_path / "config.json").write_text('{"x": 1}')
    assert ranker_module.model_id(tmp_path) != first


# --------------------------------------------------------------- real model


REAL = os.environ.get("SPICA_RANKER_DIR")
needs_model = pytest.mark.skipif(
    not REAL, reason="set SPICA_RANKER_DIR to a rxavier/spica-ranker checkout")

# Scores the published checkpoint produced for a fixed synthetic input, recorded
# when the vector-block release was published. The point is to notice any change
# to the numpy forward pass (concatenation order, standardisation, GELU) even
# without torch or onnxruntime: the artifact is the oracle.
GOLDEN = [3.77623, 4.812926, 4.278571, 1.876143,
          2.405059, 4.302184, 2.325605, 0.42454]


@needs_model
def test_numpy_forward_matches_the_published_artifact():
    model = Ranker.load(Path(REAL))
    rng = np.random.default_rng(7)
    low = rng.normal(size=(14, model.low_dim)).astype(np.float32)
    vec = rng.normal(size=(14, model.vec_dim)).astype(np.float32)
    years = np.array([1990 + i for i in range(14)], dtype=np.float32)
    emb = model.encode(low, years, vec)
    got = model.score(emb[:6], emb[6:])
    assert np.max(np.abs(got - np.array(GOLDEN, dtype=np.float32))) < 1e-5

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
HIGH = 71
LOW = 377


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

    linear("encoder.highlevel_net.0", D, HIGH)
    linear("encoder.highlevel_net.3", D, D)
    norm("encoder.highlevel_net.5")
    linear("encoder.lowlevel_net.0", D, LOW)
    norm("encoder.lowlevel_net.3")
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
            "dropout": 0.1, "year_dim": 16, "high_dim": HIGH, "low_dim": LOW,
            "n_ctx": 6,
        },
        "lowlevel_mean": np.zeros(LOW, dtype=np.float64).tolist(),
        "lowlevel_std": np.ones(LOW, dtype=np.float64).tolist(),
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
    high = np.random.default_rng(0).random(HIGH, dtype=np.float32)
    low = np.random.default_rng(1).standard_normal(LOW).astype(np.float32)
    one = model.encode(high, low, 1999)
    assert one.shape == (1, D) and one.dtype == np.float32
    many = model.encode(np.stack([high] * 3), np.stack([low] * 3), [1999, 0, 2004])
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
    assert np.allclose(whole, chunked, atol=1e-6, rtol=0)


def test_float16_candidates_are_accepted(model):
    rng = np.random.default_rng(6)
    context = rng.standard_normal((4, D)).astype(np.float32)
    candidates = rng.standard_normal((9, D)).astype(np.float32)
    exact = model.score(context, candidates)
    half = model.score(context, candidates.astype(np.float16))
    assert np.allclose(exact, half, atol=5e-3, rtol=0)


def test_bad_shapes_raise(model):
    with pytest.raises(RankerError):
        model.score(np.zeros((1, 3), dtype=np.float32),
                    np.zeros((1, D), dtype=np.float32))
    with pytest.raises(RankerError):
        model.encode(np.zeros(HIGH, dtype=np.float32),
                     np.zeros(LOW - 1, dtype=np.float32), 2000)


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


@needs_model
def test_parity_with_the_onnx_graph():
    """The numpy forward pass must reproduce the published graph to ~3e-6."""
    ort = pytest.importorskip("onnxruntime")
    directory = Path(REAL)
    onnx = directory / "onnx" / "ranker.onnx"
    if not onnx.is_file():
        pytest.skip("no onnx/ranker.onnx in SPICA_RANKER_DIR")
    model = Ranker.load(directory)
    session = ort.InferenceSession(str(onnx), providers=["CPUExecutionProvider"])
    rng = np.random.default_rng(7)
    for n_ctx in (6, 3):
        high = rng.random((n_ctx, HIGH), dtype=np.float32)
        low = rng.standard_normal((n_ctx, LOW)).astype(np.float32)
        years = rng.integers(1950, 2024, n_ctx)
        cand_high = rng.random((5, HIGH), dtype=np.float32)
        cand_low = rng.standard_normal((5, LOW)).astype(np.float32)
        cand_years = rng.integers(1950, 2024, 5)

        def year_features(values):
            known = (values > 0).astype(np.float32)
            z = np.where(values > 0,
                         (values - model.year_mean) / model.year_std, 0.0)
            return np.stack([z.astype(np.float32), known], axis=-1)

        mask = np.array([True] * n_ctx + [False] * (6 - n_ctx))
        pad = 6 - n_ctx
        feed = {
            "ctx_high": np.vstack([high, np.zeros((pad, HIGH), np.float32)])[None],
            "ctx_low": np.vstack([model.standardise(low),
                                  np.zeros((pad, LOW), np.float32)])[None],
            "ctx_year": np.vstack([year_features(years),
                                   np.zeros((pad, 2), np.float32)])[None],
            "ctx_mask": mask[None],
            "cand_high": cand_high[None],
            "cand_low": model.standardise(cand_low)[None],
            "cand_year": year_features(cand_years)[None],
        }
        expected = session.run(None, feed)[0][0]
        got = model.score(model.encode(high, low, years),
                          model.encode(cand_high, cand_low, cand_years))
        assert np.max(np.abs(got - expected)) < 3e-6

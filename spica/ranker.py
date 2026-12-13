"""The published next-track ranker, as numpy.

``rxavier/spica-ranker`` is a 1.8M-parameter model that scores one track as the
continuation of a short context from 377 low-level descriptors, 133 vector means
and the release year.
This is the whole forward pass without torch or onnxruntime.

An empty context is masked out; :meth:`Ranker.score` raises :class:`NoContext` so the
picker can fall back. GELU is the checkpoint's exact erf form, approximated in numpy.
"""

from __future__ import annotations

import json
from pathlib import Path

import numpy as np

from . import models
from .checkpoint import (
    MissingWeights,
    gelu as _gelu,
    load_safetensors,
    model_id as _model_id,
)

N_CTX = 6
D_MODEL = 256
N_HEAD = 4
HEAD_DIM = D_MODEL // N_HEAD
LAYER_NORM_EPS = 1e-5
ATTN_SCALE = np.float32(1.0 / np.sqrt(HEAD_DIM))
_CLIP = 10.0


class RankerError(RuntimeError):
    """The ranker cannot run: missing weights, bad config, no context."""


class NoContext(RankerError):
    """The ranker needs at least one aired track; use the fallback draw."""


# --------------------------------------------------------------------- maths


def _layernorm(x: np.ndarray, weight: np.ndarray, bias: np.ndarray) -> np.ndarray:
    mean = x.mean(-1, keepdims=True)
    var = x.var(-1, keepdims=True)
    return ((x - mean) / np.sqrt(var + LAYER_NORM_EPS)) * weight + bias


def _linear(x: np.ndarray, weights: dict, prefix: str) -> np.ndarray:
    return x @ weights[prefix + ".weight"].T + weights[prefix + ".bias"]


def _attention(q_in: np.ndarray, kv: np.ndarray, mask: np.ndarray,
               prefix: str, weights: dict) -> np.ndarray:
    """Multi-head attention with a key-padding mask (True = a real token)."""
    w = weights[prefix + ".in_proj_weight"]
    b = weights[prefix + ".in_proj_bias"]
    q = q_in @ w[:D_MODEL].T + b[:D_MODEL]
    k = kv @ w[D_MODEL:2 * D_MODEL].T + b[D_MODEL:2 * D_MODEL]
    v = kv @ w[2 * D_MODEL:].T + b[2 * D_MODEL:]
    n, m = len(q), len(k)
    q = q.reshape(n, N_HEAD, HEAD_DIM)
    k = k.reshape(m, N_HEAD, HEAD_DIM)
    v = v.reshape(m, N_HEAD, HEAD_DIM)
    scores = np.einsum("nhd,mhd->nhm", q, k) * ATTN_SCALE
    if not mask.all():
        scores = np.where(mask[None, None, :], scores, -np.inf)
    scores -= scores.max(axis=2, keepdims=True)
    p = np.exp(scores)
    p /= p.sum(axis=2, keepdims=True)
    out = np.einsum("nhm,mhd->nhd", p, v).reshape(n, D_MODEL)
    return out @ weights[prefix + ".out_proj.weight"].T + weights[prefix + ".out_proj.bias"]


def _self_attention(x: np.ndarray, mask: np.ndarray, prefix: str,
                    weights: dict) -> np.ndarray:
    normed = _layernorm(x, weights[prefix + ".norm1.weight"],
                        weights[prefix + ".norm1.bias"])
    x = x + _attention(normed, normed, mask, prefix + ".self_attn", weights)
    ff = _layernorm(x, weights[prefix + ".norm2.weight"],
                    weights[prefix + ".norm2.bias"])
    ff = _gelu(_linear(ff, weights, prefix + ".linear1"))
    return x + _linear(ff, weights, prefix + ".linear2")


BASE_REPO = "rxavier/spica-ranker"
WEIGHTS_FILES = ("config.json", "model.safetensors")


def fetch(directory: str | Path, log=print) -> Path:
    """Make ``directory`` the pinned checkpoint revision (manifest or latest)."""
    return models.sync("ranker", directory, repo=BASE_REPO,
                       files=WEIGHTS_FILES, log=log)


def model_id(directory: str | Path) -> str:
    """A short id for a checkpoint and its preprocessing."""
    return _model_id(directory, WEIGHTS_FILES)


# --------------------------------------------------------------------- model


class Ranker:
    """The encoder, the context transformer and the scoring head.

    ``config`` is the published ``config.json``; ``weights`` is the safetensors
    tensors by name. The dims are fixed by the release and checked on load.
    """

    def __init__(self, config: dict, weights: dict[str, np.ndarray]):
        model = config.get("model") or {}
        if int(model.get("n_ctx", 0)) != N_CTX:
            raise RankerError(f"expected n_ctx={N_CTX}, got {model.get('n_ctx')}")
        if int(model.get("d_model", 0)) != D_MODEL:
            raise RankerError(f"expected d_model={D_MODEL}, got {model.get('d_model')}")
        if int(model.get("nhead", 0)) != N_HEAD:
            raise RankerError(f"expected nhead={N_HEAD}, got {model.get('nhead')}")
        self.config = config
        self.weights = weights
        self.low_dim = int(model["low_dim"])
        self.vec_dim = int(model["vector_dim"])
        self.vec_mean = np.asarray(config["vector_mean"], dtype=np.float32)
        self.vec_std = np.asarray(config["vector_std"], dtype=np.float32)
        if len(self.vec_mean) != self.vec_dim or len(self.vec_std) != self.vec_dim:
            raise RankerError("vector_mean/std do not match vector_dim")
        if len(config["vector_columns"]) != self.vec_dim:
            raise RankerError("vector_columns do not match vector_dim")
        self.low_mean = np.asarray(config["lowlevel_mean"], dtype=np.float32)
        self.low_std = np.asarray(config["lowlevel_std"], dtype=np.float32)
        self.year_mean = float(config["year_mean"])
        self.year_std = float(config["year_std"])
        if len(self.low_mean) != self.low_dim or len(self.low_std) != self.low_dim:
            raise RankerError("lowlevel_mean/std do not match low_dim")

    @classmethod
    def load(cls, directory: str | Path) -> Ranker:
        """Load ``config.json`` and ``model.safetensors`` from a directory."""
        directory = Path(directory)
        config_path = directory / "config.json"
        weights_path = directory / "model.safetensors"
        if not config_path.is_file() or not weights_path.is_file():
            raise MissingWeights(
                f"{directory} must hold config.json and model.safetensors")
        config = json.loads(config_path.read_text())
        models.require_schema("ranker", config)
        return cls(config, load_safetensors(weights_path))

    # -------------------------------------------------------------- encoding

    def standardise(self, lowlevel: np.ndarray) -> np.ndarray:
        """The 377 selected descriptors, standardised and clipped to ±10."""
        low = np.asarray(lowlevel, dtype=np.float32)
        return np.clip((low - self.low_mean) / self.low_std, -_CLIP, _CLIP)

    def standardise_vectors(self, vectors: np.ndarray) -> np.ndarray:
        """The vector block, standardised and clipped to ±10."""
        vec = np.asarray(vectors, dtype=np.float32)
        return np.clip((vec - self.vec_mean) / self.vec_std, -_CLIP, _CLIP)

    def _year_features(self, year: np.ndarray) -> np.ndarray:
        year = np.asarray(year, dtype=np.float32).reshape(-1)
        known = (year > 0).astype(np.float32)
        z = np.where(year > 0, (year - self.year_mean) / self.year_std, 0.0)
        return np.stack([z.astype(np.float32), known], axis=-1)

    def encode(self, lowlevel: np.ndarray, year: np.ndarray,
               vectors: np.ndarray) -> np.ndarray:
        """Track features -> 256-d vectors. Raw units in, float32 out."""
        low = np.atleast_2d(np.asarray(lowlevel, dtype=np.float32))
        if low.shape[-1] != self.low_dim:
            raise RankerError(
                f"expected {self.low_dim} low-level values, got {low.shape[-1]}")
        years = np.asarray(year, dtype=np.float32).reshape(-1)
        if len(years) != len(low):
            raise RankerError("lowlevel and year rows differ")
        w = self.weights
        lo = _gelu(_linear(self.standardise(low), w, "encoder.lowlevel_net.0"))
        lo = _layernorm(lo, w["encoder.lowlevel_net.3.weight"],
                        w["encoder.lowlevel_net.3.bias"])
        vec = np.atleast_2d(np.asarray(vectors, dtype=np.float32))
        if vec.shape[-1] != self.vec_dim:
            raise RankerError(
                f"expected {self.vec_dim} vector values, got {vec.shape[-1]}")
        if len(vec) != len(low):
            raise RankerError("lowlevel and vectors rows differ")
        ve = _gelu(_linear(self.standardise_vectors(vec), w,
                           "encoder.vectors_net.0"))
        ve = _layernorm(ve, w["encoder.vectors_net.3.weight"],
                        w["encoder.vectors_net.3.bias"])
        yr = _gelu(_linear(self._year_features(year), w, "encoder.year_net.0"))
        parts = [lo, ve, yr]
        z = _linear(np.concatenate(parts, axis=-1), w, "encoder.proj.0")
        z = _layernorm(z, w["encoder.proj.1.weight"], w["encoder.proj.1.bias"])
        return _gelu(z)

    # ---------------------------------------------------------------- context

    def _context(self, embeddings: np.ndarray) -> tuple[np.ndarray, np.ndarray, np.ndarray]:
        k = len(embeddings)
        padded = np.zeros((N_CTX, D_MODEL), dtype=np.float32)
        padded[:k] = embeddings
        mask = np.zeros(N_CTX, dtype=bool)
        mask[:k] = True
        x = padded + self.weights["pos_emb.weight"]
        for layer in range(2):
            x = _self_attention(x, mask, f"ctx_enc.layers.{layer}", self.weights)
        x = _layernorm(x, self.weights["ctx_norm.weight"],
                       self.weights["ctx_norm.bias"])
        summary = (x * mask[:, None]).sum(0) / max(float(mask.sum()), 1.0)
        return x, summary.astype(np.float32), mask

    def _head(self, cand: np.ndarray, ctx: np.ndarray, summary: np.ndarray,
              mask: np.ndarray) -> np.ndarray:
        attended = _attention(cand, ctx, mask, "cross", self.weights)
        cand = _layernorm(cand + attended, self.weights["cross_norm.weight"],
                          self.weights["cross_norm.bias"])
        context = np.broadcast_to(summary, cand.shape)
        cat = np.concatenate([cand, context, cand * context], axis=-1)
        h = _gelu(_linear(cat, self.weights, "head.0"))
        return _linear(h, self.weights, "head.3").reshape(-1)

    def score(self, context: np.ndarray, candidates: np.ndarray,
              chunk: int = 8192) -> np.ndarray:
        """Logits for each candidate, given up to six context embeddings.

        ``context`` is ``(k, 256)`` with ``1 <= k <= 6``, oldest first; anything
        longer is truncated to the newest six. ``candidates`` is ``(n, 256)``,
        float32 or float16. An empty context raises :class:`NoContext`.
        """
        ctx = np.asarray(context, dtype=np.float32)
        if ctx.ndim != 2 or ctx.shape[1] != D_MODEL:
            raise RankerError(f"context must be (k, {D_MODEL}), got {ctx.shape}")
        if len(ctx) == 0:
            raise NoContext("the ranker needs at least one aired track")
        ctx = ctx[-N_CTX:]
        cand = np.asarray(candidates)
        if cand.ndim != 2 or cand.shape[1] != D_MODEL:
            raise RankerError(f"candidates must be (n, {D_MODEL}), got {cand.shape}")
        ctx_out, summary, mask = self._context(ctx)
        out = np.empty(len(cand), dtype=np.float32)
        for start in range(0, len(cand), chunk):
            block = np.asarray(cand[start:start + chunk], dtype=np.float32)
            out[start:start + len(block)] = self._head(block, ctx_out, summary, mask)
        return out


__all__ = ["Ranker", "RankerError", "MissingWeights", "NoContext", "fetch",
           "load_safetensors", "model_id"]

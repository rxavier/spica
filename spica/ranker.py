"""The published next-track ranker, as numpy.

``rxavier/spica-ranker`` (MIT) is a 1.7M-parameter model that scores one track as the
continuation of a short context. It uses the 377 low-level Essentia descriptors plus
the release year; the 71 high-level classifier probabilities are deliberately not an
input. This module is the whole forward pass without torch or onnxruntime: the track
encoder (used once per track by the analysis pass), the context transformer, the
cross-attention head (used once per pick).

Weights are the published ``model.safetensors`` plus ``config.json``. Nothing here
downloads them; the caller points at a directory that holds both.

Two details worth knowing:

- The published graph returns NaN for an empty context: every key is masked, so the
  self-attention softmax is over an empty set. A station with no aired track cannot be
  ranked; :meth:`Ranker.score` raises :class:`NoContext` instead of propagating NaN,
  and the caller draws from the fallback.
- GELU is the exact erf form, as in the checkpoint. numpy has no erf, so the
  Abramowitz-Stegun 7.1.26 rational approximation is used, written in place; its error
  is below 5e-7, which keeps the forward pass within 3e-6 of the ONNX graph.
"""

from __future__ import annotations

import hashlib
import json
import os
import shutil
import struct
import urllib.request
from pathlib import Path

import numpy as np

N_CTX = 6
D_MODEL = 256
N_HEAD = 4
HEAD_DIM = D_MODEL // N_HEAD
LAYER_NORM_EPS = 1e-5
ATTN_SCALE = np.float32(1.0 / np.sqrt(HEAD_DIM))
_SQRT2 = np.float32(np.sqrt(2.0))
_CLIP = 10.0


class RankerError(RuntimeError):
    """The ranker cannot run: missing weights, bad config, no context."""


class MissingWeights(RankerError):
    """No ``config.json`` / ``model.safetensors`` in the directory."""


class NoContext(RankerError):
    """The ranker needs at least one aired track; use the fallback draw."""


# --------------------------------------------------------------------- maths


def _erf(x: np.ndarray) -> np.ndarray:
    """erf, Abramowitz-Stegun 7.1.26, written in place (max error < 5e-7)."""
    a = np.abs(x)
    a /= _SQRT2
    t = a * np.float32(0.3275911)
    t += 1.0
    np.divide(1.0, t, out=t)
    y = t * np.float32(1.061405429)
    y -= np.float32(1.453152027)
    y *= t
    y += np.float32(1.421413741)
    y *= t
    y -= np.float32(0.284496736)
    y *= t
    y += np.float32(0.254829592)
    y *= t
    e = a * a
    np.negative(e, out=e)
    np.exp(e, out=e)
    y *= e
    np.subtract(1.0, y, out=y)
    np.copysign(y, x, out=y)
    return y


def _gelu(x: np.ndarray) -> np.ndarray:
    """Exact GELU: 0.5 x (1 + erf(x / sqrt 2))."""
    y = _erf(x)
    y += 1.0
    y *= x
    y *= 0.5
    return y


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


WEIGHTS_BASE = "https://huggingface.co/rxavier/spica-ranker/resolve/main/"
WEIGHTS_FILES = ("config.json", "model.safetensors")


def _current(directory: Path) -> bool:
    """True for the released low-level checkpoint, false for the old high-level one."""
    try:
        config = json.loads((directory / "config.json").read_text())
    except (OSError, ValueError):
        return False
    return "high_dim" not in (config.get("model") or {})


def fetch(directory: str | Path, log=print) -> Path:
    """Download the published checkpoint into ``directory`` on first use.

    A directory written by the old high-level checkpoint is replaced in place:
    the architecture changed, so its config and weights are both stale.
    """
    directory = Path(directory)
    directory.mkdir(parents=True, exist_ok=True)
    refresh = not _current(directory)
    for name in WEIGHTS_FILES:
        target = directory / name
        if target.exists() and not refresh:
            continue
        log(f"ranker: downloading {name}")
        part = target.with_name(target.name + ".part")
        with urllib.request.urlopen(WEIGHTS_BASE + name, timeout=300) as source, \
                open(part, "wb") as sink:
            shutil.copyfileobj(source, sink)
        os.replace(part, target)
    return directory


def model_id(directory: str | Path) -> str:
    """A short id for a checkpoint and its preprocessing (the embedding cache key)."""
    directory = Path(directory)
    digest = hashlib.sha256()
    for name in ("config.json", "model.safetensors"):
        digest.update((directory / name).read_bytes())
    return digest.hexdigest()[:16]


def load_safetensors(path: str | Path) -> dict[str, np.ndarray]:
    """Read a safetensors file into float32 arrays. No dependency, no copy tricks."""
    raw = Path(path).read_bytes()
    header_len = struct.unpack("<Q", raw[:8])[0]
    header = json.loads(raw[8:8 + header_len])
    base = 8 + header_len
    out: dict[str, np.ndarray] = {}
    for name, meta in header.items():
        if name == "__metadata__":
            continue
        start, end = meta["data_offsets"]
        if meta["dtype"] != "F32":
            raise MissingWeights(f"{path}: {name} is {meta['dtype']}, expected F32")
        out[name] = np.frombuffer(raw[base + start:base + end],
                                  dtype=np.float32).reshape(meta["shape"])
    return out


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
        return cls(config, load_safetensors(weights_path))

    # -------------------------------------------------------------- encoding

    def standardise(self, lowlevel: np.ndarray) -> np.ndarray:
        """The 377 selected descriptors, standardised and clipped to ±10."""
        low = np.asarray(lowlevel, dtype=np.float32)
        return np.clip((low - self.low_mean) / self.low_std, -_CLIP, _CLIP)

    def _year_features(self, year: np.ndarray) -> np.ndarray:
        year = np.asarray(year, dtype=np.float32).reshape(-1)
        known = (year > 0).astype(np.float32)
        z = np.where(year > 0, (year - self.year_mean) / self.year_std, 0.0)
        return np.stack([z.astype(np.float32), known], axis=-1)

    def encode(self, lowlevel: np.ndarray, year: np.ndarray) -> np.ndarray:
        """Track features -> 256-d vectors. Raw low-level units in, float32 out."""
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
        yr = _gelu(_linear(self._year_features(year), w, "encoder.year_net.0"))
        z = _linear(np.concatenate([lo, yr], axis=-1), w, "encoder.proj.0")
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

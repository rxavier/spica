"""Shared checkpoint plumbing: download, hash and read a model directory.

The ranker and the tagger publish the same two files (`config.json` and
`model.safetensors`) and need the same three operations. Keeping them here means a
new model is a URL and a file list, not a third copy of the download loop.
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


class MissingWeights(RuntimeError):
    """A checkpoint file is absent or holds a tensor the forward pass cannot read."""


def fetch(directory: str | Path, *, base: str, files, timeout: float = 300,
          log=print) -> Path:
    """Download the published files into ``directory`` on first use."""
    directory = Path(directory)
    directory.mkdir(parents=True, exist_ok=True)
    for name in files:
        target = directory / name
        if target.exists():
            continue
        log(f"{directory.name}: downloading {name}")
        part = target.with_name(target.name + ".part")
        with urllib.request.urlopen(base + name, timeout=timeout) as source, \
                open(part, "wb") as sink:
            shutil.copyfileobj(source, sink)
        os.replace(part, target)
    return directory


_MODEL_IDS: dict[tuple[str, tuple], str] = {}


def model_id(directory: str | Path, files) -> str:
    """A short id for a checkpoint and its preprocessing."""
    directory = Path(directory)
    paths = [directory / name for name in files]
    key = (str(directory), tuple((p.stat().st_mtime_ns, p.stat().st_size) for p in paths))
    cached = _MODEL_IDS.get(key)
    if cached is not None:
        return cached
    digest = hashlib.sha256()
    for path in paths:
        digest.update(path.read_bytes())
    value = digest.hexdigest()[:16]
    _MODEL_IDS[key] = value
    return value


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


_SQRT2 = np.float32(1.4142135623730951)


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


def gelu(x: np.ndarray) -> np.ndarray:
    """Exact GELU: 0.5 x (1 + erf(x / sqrt 2))."""
    y = _erf(x)
    y += 1.0
    y *= x
    y *= 0.5
    return y


__all__ = ["MissingWeights", "fetch", "gelu", "load_safetensors", "model_id"]

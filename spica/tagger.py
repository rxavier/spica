"""The Spotify tagger, as numpy: 377 low-level descriptors -> nine audio attributes.

``rxavier/spica-tagger`` is a small tabular student of Spotify's audio attributes.
It reads the same AcousticBrainz low-level vector the ranker uses, so a track can be
tagged from the features already in the store: no audio, no torch, no classifier
service.

The outputs are ``valence, energy, danceability, instrumentalness, acousticness,
speechiness, liveness, tempo, loudness``. ``liveness`` and ``tempo`` are weak and
must not be used for decisions; ``instrumentalness`` is the good instrumental signal.
"""

from __future__ import annotations

import hashlib
import json
import os
import shutil
import urllib.request
from pathlib import Path

import numpy as np

from .queries import tags as tag_queries
from .ranker import _gelu, load_safetensors

BASE = "https://huggingface.co/rxavier/spica-tagger/resolve/main/"
FILES = ("config.json", "model.safetensors")
TARGETS = ("valence", "energy", "danceability", "instrumentalness",
           "acousticness", "speechiness", "liveness", "tempo", "loudness")
UNIT_TARGETS = frozenset(TARGETS) - {"tempo", "loudness"}


def fetch(directory: str | Path, log=print) -> Path:
    """Download the published tagger into ``directory`` on first use."""
    directory = Path(directory)
    directory.mkdir(parents=True, exist_ok=True)
    for name in FILES:
        target = directory / name
        if target.exists():
            continue
        log(f"tagger: downloading {name}")
        part = target.with_name(target.name + ".part")
        with urllib.request.urlopen(BASE + name, timeout=120) as source, \
                open(part, "wb") as sink:
            shutil.copyfileobj(source, sink)
        os.replace(part, target)
    return directory


_MODEL_IDS: dict[tuple[str, tuple], str] = {}


def model_id(directory: str | Path) -> str:
    directory = Path(directory)
    files = [directory / name for name in FILES]
    key = (str(directory), tuple((p.stat().st_mtime_ns, p.stat().st_size) for p in files))
    cached = _MODEL_IDS.get(key)
    if cached is not None:
        return cached
    digest = hashlib.sha256()
    for path in files:
        digest.update(path.read_bytes())
    value = digest.hexdigest()[:16]
    _MODEL_IDS[key] = value
    return value


class Tagger:
    def __init__(self, config: dict, weights: dict[str, np.ndarray]):
        self.config = config
        self.weights = weights
        self.feature_columns = list(config["feature_columns"])
        self.targets = list(config["targets"])
        if tuple(self.targets) != tuple(tag_queries.TARGETS):
            raise ValueError(
                "tagger target order does not match the tag table")
        self.target_index = {name: i for i, name in enumerate(self.targets)}
        self._indices: dict[tuple[str, ...], list[int]] = {}
        self.mean = np.asarray(config["feature_mean"], dtype=np.float32)
        self.std = np.asarray(config["feature_std"], dtype=np.float32)
        self.clip = float(config.get("clip", 10.0))
        self.target_mean = np.asarray(config["target_mean"], dtype=np.float32)
        self.target_std = np.asarray(config["target_std"], dtype=np.float32)
        if len(self.mean) != len(self.feature_columns):
            raise ValueError("feature_mean does not match feature_columns")

    @classmethod
    def load(cls, directory: str | Path) -> Tagger:
        directory = Path(directory)
        config_path = directory / "config.json"
        weights_path = directory / "model.safetensors"
        if not config_path.is_file() or not weights_path.is_file():
            raise FileNotFoundError(f"{directory} must hold config.json and model.safetensors")
        return cls(json.loads(config_path.read_text()), load_safetensors(weights_path))

    def indices(self, dims: list[str]) -> list[int]:
        """Map the tagger's columns onto the store's ``ll_`` descriptor names."""
        where = {name: i for i, name in enumerate(dims)}
        try:
            return [where["ll_" + name] for name in self.feature_columns]
        except KeyError as exc:
            raise ValueError(f"the store has no descriptor {exc}") from None

    def select(self, lowlevel: np.ndarray, dims: list[str]) -> np.ndarray:
        low = np.asarray(lowlevel, dtype=np.float32)
        key = tuple(dims)
        indices = self._indices.get(key)
        if indices is None:
            indices = self._indices[key] = self.indices(dims)
        return low[..., indices]

    def _linear(self, x: np.ndarray, name: str) -> np.ndarray:
        return x @ self.weights[f"net.{name}.weight"].T + self.weights[f"net.{name}.bias"]

    def score(self, features: np.ndarray) -> np.ndarray:
        """Selected 377 low-level values (n, 377) -> (n, 9) tags."""
        x = np.atleast_2d(np.asarray(features, dtype=np.float32))
        x = np.clip((x - self.mean) / self.std, -self.clip, self.clip)
        h = _gelu(self._linear(x, "0"))
        h = _gelu(self._linear(h, "3"))
        y = self._linear(h, "6") * self.target_std + self.target_mean
        for i, name in enumerate(self.targets):
            if name in UNIT_TARGETS:
                y[:, i] = np.clip(y[:, i], 0.0, 1.0)
        return y.astype(np.float32)

    def score_low(self, lowlevel: np.ndarray, dims: list[str]) -> np.ndarray:
        return self.score(self.select(lowlevel, dims))


__all__ = ["Tagger", "TARGETS", "UNIT_TARGETS", "fetch", "model_id"]

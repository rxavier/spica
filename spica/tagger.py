"""The Spotify tagger, as numpy: 377 low-level descriptors + 133 vector means -> nine
audio attributes.

``rxavier/spica-tagger`` is a small tabular student of Spotify's audio attributes.
It reads the same AcousticBrainz descriptors the ranker uses -- the scalar block and
the mfcc/gfcc/band vector means -- so a track can be tagged from the features already
in the store: no audio, no torch, no classifier service. A tagger-2 artifact
takes both blocks; a tagger-1 artifact takes only the scalar one.

The outputs are ``valence, energy, danceability, instrumentalness, acousticness,
speechiness, liveness, tempo, loudness``. ``liveness`` and ``tempo`` are weak and
must not be used for decisions; ``instrumentalness`` is the good instrumental signal.
"""

from __future__ import annotations

import json
from pathlib import Path

import numpy as np

from . import models
from .checkpoint import (
    gelu,
    load_safetensors,
    model_id as _model_id,
)
from .queries import tags as tag_queries

BASE_REPO = "rxavier/spica-tagger"
FILES = ("config.json", "model.safetensors")
TARGETS = ("valence", "energy", "danceability", "instrumentalness",
           "acousticness", "speechiness", "liveness", "tempo", "loudness")
UNIT_TARGETS = frozenset(TARGETS) - {"tempo", "loudness"}


def fetch(directory: str | Path, log=print) -> Path:
    """Make ``directory`` the pinned tagger revision (manifest or latest)."""
    return models.sync("tagger", directory, repo=BASE_REPO, files=FILES, log=log)


def model_id(directory: str | Path) -> str:
    return _model_id(directory, FILES)


class Tagger:
    def __init__(self, config: dict, weights: dict[str, np.ndarray]):
        self.config = config
        self.weights = weights
        self.schema = models.require_schema("tagger", config)
        self.feature_columns = list(config["feature_columns"])
        # tagger-1 is the 377-descriptor artifact; tagger-2 adds the vector block.
        # Both load, so an app that knows tagger-2 can run while an older artifact
        # is still installed. The declared schema and the config must agree.
        if self.schema == "tagger-2":
            if not config.get("vector_columns"):
                raise ValueError("tagger-2 artifact carries no vector_columns")
            self.vector_columns = list(config["vector_columns"])
        elif config.get("vector_columns"):
            raise ValueError(
                "tagger-1 artifact carries vector_columns; schema and config disagree")
        else:
            self.vector_columns = []
        self.targets = list(config["targets"])
        if tuple(self.targets) != tuple(tag_queries.TARGETS):
            raise ValueError(
                "tagger target order does not match the tag table")
        self.target_index = {name: i for i, name in enumerate(self.targets)}
        self._indices: dict[tuple[str, ...], list[int]] = {}
        self._vector_indices: dict[tuple[str, ...], list[int]] = {}
        self.mean = np.asarray(config["feature_mean"], dtype=np.float32)
        self.std = np.asarray(config["feature_std"], dtype=np.float32)
        self.clip = float(config.get("clip", 10.0))
        self.target_mean = np.asarray(config["target_mean"], dtype=np.float32)
        self.target_std = np.asarray(config["target_std"], dtype=np.float32)
        self.vector_mean = np.asarray(
            config["vector_mean"] if self.vector_columns else np.zeros(0),
            dtype=np.float32)
        self.vector_std = np.asarray(
            config["vector_std"] if self.vector_columns else np.ones(0),
            dtype=np.float32)
        if len(self.mean) != len(self.feature_columns) or \
                len(self.std) != len(self.feature_columns):
            raise ValueError("feature_mean/std do not match feature_columns")
        if self.vector_columns and (
                len(self.vector_mean) != len(self.vector_columns)
                or len(self.vector_std) != len(self.vector_columns)):
            raise ValueError("vector_mean/std do not match vector_columns")
        if self.weights:
            width = int(self.weights["net.0.weight"].shape[1])
            described = len(self.feature_columns) + len(self.vector_columns)
            if width != described:
                raise ValueError(
                    f"tagger weights take {width} inputs but the config describes "
                    f"{described} columns")

    @classmethod
    def load(cls, directory: str | Path) -> Tagger:
        directory = Path(directory)
        config_path = directory / "config.json"
        weights_path = directory / "model.safetensors"
        if not config_path.is_file() or not weights_path.is_file():
            raise FileNotFoundError(f"{directory} must hold config.json and model.safetensors")
        config = json.loads(config_path.read_text())
        models.require_schema("tagger", config)
        return cls(config, load_safetensors(weights_path))

    def indices(self, dims: list[str]) -> list[int]:
        """Map the tagger's columns onto the store's ``ll_`` descriptor names."""
        where = {name: i for i, name in enumerate(dims)}
        try:
            return [where["ll_" + name] for name in self.feature_columns]
        except KeyError as exc:
            raise ValueError(f"the store has no descriptor {exc}") from None

    def vector_indices(self, dims: list[str]) -> list[int]:
        """Map the vector-block columns onto the store's vector dimensions."""
        where = {name: i for i, name in enumerate(dims)}
        try:
            return [where[name] for name in self.vector_columns]
        except KeyError as exc:
            raise ValueError(f"the store has no vector descriptor {exc}") from None

    def select(self, lowlevel: np.ndarray, dims: list[str],
               vectors: np.ndarray | None = None,
               vector_dims: list[str] | None = None) -> np.ndarray:
        low = np.asarray(lowlevel, dtype=np.float32)
        key = tuple(dims)
        indices = self._indices.get(key)
        if indices is None:
            indices = self._indices[key] = self.indices(dims)
        if not self.vector_columns:
            # tagger-1: the artifact only reads the scalar block.
            return low[..., indices]
        if vectors is None:
            raise ValueError("this tagger takes the vector block; no vectors were passed")
        if not vector_dims:
            raise ValueError("vector_dims are required by this tagger")
        vkey = tuple(vector_dims)
        vidx = self._vector_indices.get(vkey)
        if vidx is None:
            vidx = self._vector_indices[vkey] = self.vector_indices(vector_dims)
        vec = np.asarray(vectors, dtype=np.float32)[..., vidx]
        return np.concatenate([low[..., indices], vec], axis=-1)

    def _linear(self, x: np.ndarray, name: str) -> np.ndarray:
        return x @ self.weights[f"net.{name}.weight"].T + self.weights[f"net.{name}.bias"]

    def score(self, features: np.ndarray) -> np.ndarray:
        """Selected input values (n, 377 [ + 133]) -> (n, 9) tags."""
        x = np.atleast_2d(np.asarray(features, dtype=np.float32))
        n = len(self.feature_columns)
        low = np.clip((x[:, :n] - self.mean) / self.std, -self.clip, self.clip)
        if self.vector_columns:
            vec = np.clip((x[:, n:] - self.vector_mean) / self.vector_std,
                          -self.clip, self.clip)
            x = np.concatenate([low, vec], axis=1)
        else:
            x = low
        h = gelu(self._linear(x, "0"))
        h = gelu(self._linear(h, "3"))
        y = self._linear(h, "6") * self.target_std + self.target_mean
        for i, name in enumerate(self.targets):
            if name in UNIT_TARGETS:
                y[:, i] = np.clip(y[:, i], 0.0, 1.0)
        return y.astype(np.float32)

    def score_low(self, lowlevel: np.ndarray, dims: list[str],
                  vectors: np.ndarray | None = None,
                  vector_dims: list[str] | None = None) -> np.ndarray:
        return self.score(self.select(lowlevel, dims, vectors, vector_dims))


__all__ = ["Tagger", "TARGETS", "UNIT_TARGETS", "fetch", "model_id"]

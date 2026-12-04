"""One track from audio to a stored feature row and embedding.

The worker downloads the audio and hands this module a path; everything else —
download, progress, concurrency, temp cleanup — stays outside, so the pipeline is
testable with a fake extractor and a fake classifier.

An analysis is two stages, deliberately separate:

- features: one extractor pass and the Gaia chain, versioned by
  ``features.FEATURE_VERSION``;
- embedding: the ranker encoder over stored features, versioned by the model id.

A new model re-embeds without decoding audio; a new extractor recomputes both.
"""

from __future__ import annotations

import hashlib
import tempfile
from dataclasses import dataclass
from pathlib import Path

import numpy as np

from spica import features
from spica import ranker as ranker_module

from . import extractor as extractor_module
from .gaia import Classifier


def file_md5(path: str | Path) -> str:
    digest = hashlib.md5()
    with open(path, "rb") as handle:
        for block in iter(lambda: handle.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def year_for(row) -> int:
    """The recording's earliest official release year, album year as fallback."""
    try:
        recorded = int(row["mbz_year"] or 0)
    except (IndexError, KeyError):
        recorded = 0
    return recorded or int(row["year"] or 0)


@dataclass
class Analyzer:
    binary: Path
    gaia: Classifier
    ranker: ranker_module.Ranker
    model: str
    high_columns: list[str]

    @classmethod
    def build(cls, *, binary, models_dir, ranker_dir) -> Analyzer:
        ranker = ranker_module.Ranker.load(ranker_dir)
        return cls(binary=Path(binary), gaia=Classifier(models_dir), ranker=ranker,
                   model=ranker_module.model_id(ranker_dir),
                   high_columns=list(ranker.config["highlevel_columns"]))

    @classmethod
    def load(cls, *, extractor_dir, models_dir, ranker_dir, log=print) -> Analyzer:
        binary = extractor_module.fetch(extractor_dir, log=log)
        models = extractor_module.fetch_models(models_dir, log=log)
        ranker_module.fetch(ranker_dir, log=log)
        return cls.build(binary=binary, models_dir=models, ranker_dir=ranker_dir)

    # ------------------------------------------------------------- analysis

    def analyze(self, conn, row, audio: str | Path) -> features.Feature:
        """Extract, classify, store and embed one downloaded track."""
        audio = Path(audio)
        md5 = file_md5(audio)
        year = year_for(row)
        existing = features.find_md5(conn, md5) if md5 else None
        if existing is not None:
            low, high, gain = existing.lowlevel, existing.highlevel, existing.replay_gain
        else:
            with tempfile.TemporaryDirectory() as tmp:
                doc = extractor_module.run(self.binary, audio,
                                           Path(tmp) / "analysis.json")
            names, low = extractor_module.flatten(doc)
            high = self.gaia.vector(doc, self.high_columns)
            gain = extractor_module.replay_gain(doc)
            features.register_dimensions(conn, names, self.high_columns)
        feature = features.Feature(
            track_id=row["id"], lowlevel=low, highlevel=high, year=year,
            md5=md5, replay_gain=gain)
        features.save(conn, feature)
        self.embed(conn, feature)
        return feature

    # ------------------------------------------------------------ embedding

    def embed(self, conn, feature: features.Feature) -> None:
        low = features.select(conn, feature, self.low_columns)
        vector = self.ranker.encode(feature.highlevel, low, [feature.year])[0]
        features.save_embedding(conn, feature.track_id, vector, self.model,
                                feature.year)

    def embed_pending(self, conn, *, limit: int | None = None) -> int:
        return embed_pending(conn, self.ranker, self.model, limit=limit)

    @property
    def low_columns(self) -> list[str]:
        return list(self.ranker.config["lowlevel_columns"])


def embed_pending(conn, ranker, model: str, *, limit: int | None = None) -> int:
    """Embed stored features with no current vector. Cheap; no audio."""
    rows = features.embedding_todo(conn, model)
    if limit is not None:
        rows = rows[:limit]
    low_columns = list(ranker.config["lowlevel_columns"])
    for row in rows:
        low_all = np.frombuffer(row["lowlevel"], dtype=np.float32)
        high = np.frombuffer(row["highlevel"], dtype=np.float32)
        year = int(row["year"])
        low = features.select_values(conn, low_all, low_columns)
        vector = ranker.encode(high, low, [year])[0]
        features.save_embedding(conn, row["track_id"], vector, model, year)
    return len(rows)

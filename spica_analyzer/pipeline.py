"""One track from audio to a stored feature row and embedding.

The worker downloads the audio and hands this module a path; everything else —
download, progress, concurrency, temp cleanup — stays outside, so the pipeline is
testable with a fake extractor.

An analysis is two stages, deliberately separate:

- features: one extractor pass, versioned by ``features.FEATURE_VERSION``;
- embedding: the ranker encoder over stored features, versioned by the model id.

A new model re-embeds without decoding audio; a new extractor recomputes both.
"""

from __future__ import annotations

import gzip
import hashlib
import json
import os
import tempfile
from dataclasses import dataclass
from pathlib import Path

import numpy as np

from spica import config, features
from spica import ranker as ranker_module
from spica import tagger as tagger_module
from spica import tags as tag_store

from . import extractor as extractor_module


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
    ranker: ranker_module.Ranker
    tagger: tagger_module.Tagger
    model: str
    tagger_version: str

    @classmethod
    def build(cls, *, binary, ranker_dir, tagger_dir) -> Analyzer:
        # Resolve once: the id stored with a row must name the artifact that
        # actually produced it, even if the symlink is swapped mid-job.
        ranker_dir = Path(ranker_dir).resolve()
        tagger_dir = Path(tagger_dir).resolve()
        ranker = ranker_module.Ranker.load(ranker_dir)
        tagger = tagger_module.Tagger.load(tagger_dir)
        return cls(binary=Path(binary), ranker=ranker, tagger=tagger,
                   model=ranker_module.model_id(ranker_dir),
                   tagger_version=tag_store.current_version(tagger_dir))

    @classmethod
    def load(cls, *, extractor_dir, ranker_dir, tagger_dir, log=print) -> Analyzer:
        binary = extractor_module.fetch(extractor_dir, log=log)
        ranker_module.fetch(ranker_dir, log=log)
        tagger_module.fetch(tagger_dir, log=log)
        return cls.build(binary=binary, ranker_dir=ranker_dir,
                         tagger_dir=tagger_dir)

    # ------------------------------------------------------------- analysis

    def analyze(self, conn, row, audio: str | Path) -> features.Feature:
        """Extract, classify, store and embed one downloaded track."""
        audio = Path(audio)
        md5 = file_md5(audio)
        year = year_for(row)
        existing = features.find_md5(conn, md5) if md5 else None
        if existing is not None:
            low, gain, vec = existing.lowlevel, existing.replay_gain, existing.vectors
        else:
            with tempfile.TemporaryDirectory() as tmp:
                doc = extractor_module.run(self.binary, audio,
                                           Path(tmp) / "analysis.json")
            _dump_raw(md5, doc)
            names, low = extractor_module.flatten(doc)
            vec_names, vec = extractor_module.flatten_vectors(doc)
            gain = extractor_module.replay_gain(doc)
            features.register_dimensions(conn, names, vec_names)
        feature = features.Feature(
            track_id=row["id"], lowlevel=low, vectors=vec, year=year, md5=md5,
            replay_gain=gain)
        features.save(conn, feature)
        self.tag(conn, feature)
        self.embed(conn, feature)
        return feature

    # ---------------------------------------------------------------- tags

    def tag(self, conn, feature: features.Feature) -> None:
        dims = features.dimensions(conn)
        # The tagger maps its columns onto the store's dimensions itself: hand it
        # the raw block and the store's names, not a pre-selected copy.
        vector_dims = features.dimensions(conn, features.VEC)
        values = self.tagger.score_low(feature.lowlevel, dims, feature.vectors,
                                       vector_dims)[0]
        tag_store.save(conn, feature.track_id, values, version=self.tagger_version)

    def tag_pending(self, conn, *, log=print) -> int:
        return tag_store.ensure(conn, self.tagger, version=self.tagger_version,
                                log=log)

    # ------------------------------------------------------------ embedding

    def embed(self, conn, feature: features.Feature) -> None:
        low = features.select(conn, feature, self.low_columns)
        vec = self.vectors_of(conn, feature)
        vector = self.ranker.encode(low, [feature.year], vec)[0]
        features.save_embedding(conn, feature.track_id, vector, self.model,
                                feature.year)

    def embed_pending(self, conn, *, limit: int | None = None) -> int:
        return embed_pending(conn, self.ranker, self.model, limit=limit)

    @property
    def low_columns(self) -> list[str]:
        return list(self.ranker.config["lowlevel_columns"])

    @property
    def vector_columns(self) -> list[str]:
        return list(self.ranker.config.get("vector_columns") or [])

    def vectors_of(self, conn, feature: features.Feature) -> np.ndarray:
        return features.select_vectors(conn, feature, self.vector_columns)


def _dump_raw(md5: str, doc: dict) -> None:
    """Keep the extractor's own JSON, keyed by audio md5.

    Extraction costs ~27 s a track; the whole output is ~28 KB gzipped. Keeping it
    means a changed flattening (a new feature version, a field that turned out to
    be useful) is a re-flatten from these files, never another audio pass. Keyed
    by md5 so duplicate audio, which the store already dedupes, shares one dump.
    """
    if not md5:
        return
    directory = config.EXTRACT_DIR / md5[:2]
    directory.mkdir(parents=True, exist_ok=True)
    target = directory / f"{md5}.json.gz"
    if target.is_file():
        return
    tmp = directory / f".{md5}.tmp"
    with gzip.open(tmp, "wt", encoding="utf-8", compresslevel=6) as fh:
        json.dump(doc, fh, separators=(",", ":"))
    os.replace(tmp, target)


def embed_pending(conn, ranker, model: str, *, limit: int | None = None) -> int:
    """Embed stored features with no current vector. Cheap; no audio."""
    rows = features.embedding_todo(conn, model)
    if limit is not None:
        rows = rows[:limit]
    low_columns = list(ranker.config["lowlevel_columns"])
    vector_columns = list(ranker.config.get("vector_columns") or [])
    for row in rows:
        low_all = np.frombuffer(row["lowlevel"], dtype=np.float32)
        year = int(row["year"])
        low = features.select_values(conn, low_all, low_columns)
        vec = features.select_block(
            conn, np.frombuffer(row["vectors"], dtype=np.float32),
            vector_columns, features.VEC)
        vector = ranker.encode(low, [year], vec)[0]
        features.save_embedding(conn, row["track_id"], vector, model, year)
    return len(rows)

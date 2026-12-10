"""The Essentia feature store: one row of features plus one 256-d embedding per track.

Two stages write here and one reads:

- the analysis pass fetches audio, runs the AcousticBrainz extractor, and saves
  :class:`Feature` (all 443 low-level values and the year);
- the embedding pass runs :class:`spica.ranker.Ranker` over stored features and
  saves the vector, keyed by the model id;
- the picker loads the vectors and never touches the raw features.

The feature version covers the extractor and the flattening. The embedding model id
covers the checkpoint and its preprocessing. Bumping either one invalidates exactly
its stage: a new model re-embeds without decoding audio, a new extractor recomputes
everything.
"""

from __future__ import annotations

import os
import sqlite3
import time
from dataclasses import dataclass, field
from pathlib import Path

import numpy as np

from . import config, db
from . import ranker as ranker_module
from .queries import features as feature_queries
from .queries import tracks as track_queries

# The extractor's self-reported vintage and the flattening.
EXTRACTOR = "essentia 2.1-beta2 / music 1.0 / lowlevel"
# /2 adds the vector block (mfcc, gfcc, band means) beside the 443 scalars, so
# rows written under /1 cannot be mixed with them.
FEATURE_VERSION = "ab-music-1.0/lowlevel/2"

LOW = "low"
VEC = "vectors"


class FeatureError(RuntimeError):
    """The store and the extractor disagree about the feature contract."""


@dataclass(frozen=True)
class Feature:
    """One track's extractor output, in the model's units."""

    track_id: str
    lowlevel: np.ndarray
    vectors: np.ndarray | None = None
    year: int = 0
    replay_gain: float | None = None
    md5: str = ""
    extractor: str = EXTRACTOR
    version: str = FEATURE_VERSION
    analyzed_at: int = 0


@dataclass(frozen=True)
class Embeddings:
    """Every current embedding, in one array. Index by track id via ``rows``."""

    ids: tuple[str, ...]
    rows: dict[str, int] = field(default_factory=dict)
    vectors: np.ndarray = field(default_factory=lambda: np.empty((0, 0), np.float16))

    def __len__(self) -> int:
        return len(self.ids)

    def __contains__(self, track_id: str) -> bool:
        return track_id in self.rows


def store_path() -> Path:
    return config.STATE_DIR / "analysis.db"


def connect(path: str | Path | None = None, *, create: bool = False,
            readonly: bool = False):
    """The optional store: None when it does not exist and is not being created."""
    return db.open_store(
        path or store_path(), create=create, readonly=readonly,
        timeout=10.0 if readonly else 30.0, ensure=feature_queries.ensure_schema)


def _blob(values: np.ndarray, dtype) -> bytes:
    return np.ascontiguousarray(values, dtype=dtype).tobytes()


def _array(blob: bytes, dtype) -> np.ndarray:
    return np.frombuffer(blob, dtype=dtype).copy()


def _feature(row) -> Feature:
    return Feature(
        track_id=row["track_id"],
        lowlevel=_array(row["lowlevel"], np.float32),
        vectors=(_array(row["vectors"], np.float32)
                 if row["vectors"] is not None else None),
        year=int(row["year"]),
        replay_gain=row["replay_gain"],
        md5=row["audio_md5"],
        extractor=row["extractor"],
        version=row["version"],
        analyzed_at=int(row["analyzed_at"]),
    )


def dimensions(conn, kind: str = LOW) -> list[str]:
    return feature_queries.dims(conn, kind)


def register_dimensions(conn, low_names: list[str],
                        vector_names: list[str] | None = None) -> None:
    """Record the extractor's scalar and vector names once, in order.

    A changed set is a different feature contract, not a migration: bump
    ``FEATURE_VERSION`` and re-analyse rather than silently mixing columns.
    """
    if len(set(low_names)) != len(low_names):
        raise FeatureError("duplicate low dimensions")
    existing = feature_queries.dims(conn, LOW)
    if existing and existing != list(low_names):
        raise FeatureError(
            "low dimensions changed; bump FEATURE_VERSION and re-analyse")
    if not existing:
        feature_queries.set_dims(conn, LOW, list(low_names))

    if vector_names is None:
        return
    if len(set(vector_names)) != len(vector_names):
        raise FeatureError("duplicate vector dimensions")
    existing_vec = feature_queries.dims(conn, VEC)
    if existing_vec and existing_vec != list(vector_names):
        raise FeatureError(
            "vector dimensions changed; bump FEATURE_VERSION and re-analyse")
    if not existing_vec:
        feature_queries.set_dims(conn, VEC, list(vector_names))


def save(conn, feature: Feature) -> None:
    low = np.asarray(feature.lowlevel, dtype=np.float32).reshape(-1)
    low_dims = feature_queries.dims(conn, LOW)
    if not low_dims or len(low) != len(low_dims):
        raise FeatureError(
            f"low-level vector has {len(low)} values, store expects {len(low_dims)}")
    vec_blob = None
    if feature.vectors is not None:
        vec = np.asarray(feature.vectors, dtype=np.float32).reshape(-1)
        vec_dims = feature_queries.dims(conn, VEC)
        if not vec_dims or len(vec) != len(vec_dims):
            raise FeatureError(
                f"vector block has {len(vec)} values, store expects {len(vec_dims)}")
        vec_blob = _blob(vec, np.float32)
    feature_queries.insert_feature(conn, (
        feature.track_id, feature.md5, feature.extractor, feature.version,
        _blob(low, np.float32), vec_blob, feature.replay_gain,
        int(feature.year), int(feature.analyzed_at or time.time()),
    ))


def get(conn, track_id: str) -> Feature | None:
    row = feature_queries.feature_row(conn, track_id)
    return _feature(row) if row else None


def save_skip(conn, track_id: str, reason: str,
              version: str = FEATURE_VERSION) -> None:
    """Remember a track that has no usable audio, so the backfill stops retrying it.

    Keyed by track id, not audio md5: a silent file is a property of the library
    entry. Replacing the audio needs a manual clear or a version bump.
    """
    feature_queries.insert_skip(conn, (track_id, version, reason, int(time.time())))


def find_md5(conn, md5: str, version: str = FEATURE_VERSION) -> Feature | None:
    """The first track with the same audio, to copy features without re-extracting."""
    if not md5:
        return None
    row = feature_queries.row_for_md5(conn, md5, version)
    return _feature(row) if row else None


def todo(index_conn, conn, *, limit: int | None = None,
         version: str = FEATURE_VERSION, skip=None) -> list:
    """Playable tracks with no current features, newest first.

    ``skip`` is the set of tracks whose year is still being fetched. Analysis must
    not bake the album year into an embedding just because the years job has not
    reached the release yet, so those tracks wait for it instead of racing it.

    The analyzer reads the audio from the Subsonic API, so this returns index rows
    (id, artist, album_artist, uri, fetched_at, duration); the caller fetches.
    """
    analysed = feature_queries.feature_ids(conn, version)
    skipped = feature_queries.skip_ids(conn, version) | (skip or set())
    if limit == 0:
        return []
    out = []
    for row in track_queries.playable_rows(index_conn):
        if row["id"] in analysed or row["id"] in skipped:
            continue
        if limit is not None and len(out) >= limit:
            break
        out.append(row)
    return out


def select(conn, feature: Feature, names: list[str]) -> np.ndarray:
    """A model's descriptor subset, in its order, from the stored 443."""
    return select_values(conn, feature.lowlevel, names)


def select_vectors(conn, feature: Feature, names: list[str]) -> np.ndarray | None:
    """A model's vector-block subset, in its order, from the stored block."""
    if feature.vectors is None:
        return None
    return select_block(conn, feature.vectors, names, VEC)


def select_block(conn, values: np.ndarray, names: list[str], kind: str) -> np.ndarray:
    dims = feature_queries.dims(conn, kind)
    where = {name: i for i, name in enumerate(dims)}
    try:
        return np.array([values[where[name]] for name in names], dtype=np.float32)
    except KeyError as exc:
        raise FeatureError(f"the store has no {kind} dimension {exc}") from None


def select_values(conn, lowlevel: np.ndarray, names: list[str]) -> np.ndarray:
    dims = feature_queries.dims(conn, LOW)
    where = {name: i for i, name in enumerate(dims)}
    try:
        return np.array([lowlevel[where[name]] for name in names], dtype=np.float32)
    except KeyError as exc:
        raise FeatureError(f"the store has no descriptor {exc}") from None


def scalar_by_track(conn, name: str) -> dict[str, float]:
    """One stored low-level descriptor per track, decoded from the blobs."""
    dims = feature_queries.dims(conn, LOW)
    try:
        index = dims.index(name)
    except ValueError:
        return {}
    out: dict[str, float] = {}
    for row in feature_queries.feature_rows(conn, FEATURE_VERSION):
        values = np.frombuffer(row["lowlevel"], dtype=np.float32)
        out[row["track_id"]] = float(values[index])
    return out


def save_embedding(conn, track_id: str, vector: np.ndarray, model: str,
                   year: int = 0) -> None:
    vec = np.asarray(vector, dtype=np.float16).reshape(-1)
    if vec.size == 0:
        raise FeatureError("empty embedding")
    feature_queries.insert_embedding(conn, (
        track_id, model, int(year), _blob(vec, np.float16), int(time.time())))


def embeddings(conn, model: str) -> Embeddings:
    """Every embedding for one model as a single (n, 256) float16 array."""
    rows = feature_queries.embedding_rows(conn, model)
    if not rows:
        return Embeddings(ids=())
    width = len(rows[0]["vector"]) // 2
    vectors = np.empty((len(rows), width), dtype=np.float16)
    ids: list[str] = []
    index: dict[str, int] = {}
    for i, row in enumerate(rows):
        vec = _array(row["vector"], np.float16)
        if vec.size != width:
            raise FeatureError("embeddings disagree about their width")
        vectors[i] = vec
        ids.append(row["track_id"])
        index[row["track_id"]] = i
    return Embeddings(ids=tuple(ids), rows=index, vectors=vectors)


def embedding_todo(conn, model: str, version: str = FEATURE_VERSION) -> list:
    """Feature rows whose embedding is missing, from an old model or an old year."""
    return feature_queries.embedding_todo(conn, model, version)


def sync_years(index_conn, conn, version: str = FEATURE_VERSION) -> int:
    """Copy the model's year from the index into the stored features.

    The feature row keeps the year the embedding was built with. When the years job
    replaces an album year with a first release, moving the feature year makes
    `embedding_todo` rebuild exactly the vectors that depended on it — no audio
    decoding, because the low-level features are unchanged.
    """
    rows = feature_queries.feature_years(conn, version)
    years = track_queries.years_by_ids(
        index_conn, [row["track_id"] for row in rows])
    updates = []
    for row in rows:
        year = int(years.get(row["track_id"]) or 0)
        if year != int(row["year"] or 0):
            updates.append((year, row["track_id"]))
    feature_queries.set_years(conn, updates)
    return len(updates)


def coverage(index_conn, conn) -> dict:
    """Feature coverage over the playable library, intersected with the live index."""
    playable = set(track_queries.playable_ids(index_conn))
    known = playable & feature_queries.feature_ids(conn, FEATURE_VERSION)
    return db.coverage(len(known), len(playable))


def embedding_coverage(index_conn, conn, model: str) -> dict:
    playable = set(track_queries.playable_ids(index_conn))
    known = playable & feature_queries.embedding_ids(conn, model)
    return db.coverage(len(known), len(playable))


_COVERAGE: tuple[int, float, dict] | None = None


def coverage_for(index_conn) -> dict | None:
    """Feature and embedding coverage for the console, or None when analysis is off."""
    global _COVERAGE
    if not config.ANALYSIS:
        return None
    now = time.monotonic()
    if (_COVERAGE is not None and _COVERAGE[0] == id(index_conn)
            and now - _COVERAGE[1] < 5.0):
        return _COVERAGE[2]
    conn = connect(readonly=True)
    if conn is None:
        return None
    try:
        out = {"features": coverage(index_conn, conn)}
        try:
            model = ranker_module.model_id(config.RANKER_DIR)
        except OSError:
            model = None
        out["embeddings"] = (embedding_coverage(index_conn, conn, model)
                             if model else None)
        _COVERAGE = (id(index_conn), now, out)
        return out
    except Exception:  # noqa: BLE001 - an old schema means "not analysed"
        return None
    finally:
        conn.close()


PRUNE_KEEP = 0.9
# The backup is for a mass deletion, not a routine one. Copy the store only when
# the batch would remove at least this many rows and this share of the store.
PRUNE_BACKUP_MIN = 500
PRUNE_BACKUP_SHARE = 0.01


def prune(index_conn, conn, *, log=print) -> int:
    """Drop analysis rows for tracks the library no longer has.

    Covers every version and the skip entries, not just the current feature
    version: an old row for a track that left is just as dead, and skips are not in
    ``feature_ids`` at all.

    Guarded against an index that is partial or names the same library differently:
    at least nine in ten stored ids must still be in the playable set. An unmounted
    volume, a scan that dropped albums or a re-import with new ids therefore leaves
    the store alone. A mass prune first copies the store to ``analysis.db.bak``
    beside it (at least ``PRUNE_BACKUP_MIN`` rows and ``PRUNE_BACKUP_SHARE`` of the
    store), so even a wrong delete is recoverable; if that copy fails, nothing is
    deleted.
    """
    known = set(track_queries.playable_ids(index_conn))
    stored = feature_queries.stored_ids(conn)
    if not stored or not known:
        return 0
    if len(stored & known) < len(stored) * PRUNE_KEEP:
        return 0
    stale = stored - known
    threshold = max(PRUNE_BACKUP_MIN, int(len(stored) * PRUNE_BACKUP_SHARE))
    if len(stale) >= threshold and not _backup_store(conn, log=log):
        return 0
    feature_queries.delete_tracks(conn, sorted(stale))
    return len(stale)


def _backup_store(conn, *, log=print) -> bool:
    """One rolling copy of the store beside it, taken before a large delete."""
    source = feature_queries.store_file(conn)
    if not source or source == ":memory:":
        return True
    target = Path(source).with_name(Path(source).name + ".bak")
    part = target.with_name(target.name + ".part")
    part.unlink(missing_ok=True)
    try:
        copy = sqlite3.connect(part)
        try:
            conn.backup(copy)
        finally:
            copy.close()
        os.replace(part, target)
    except (OSError, sqlite3.Error) as exc:
        part.unlink(missing_ok=True)
        log(f"analysis: could not back up the store ({exc}); not pruning")
        return False
    return True


def prune_library(index_conn, *, log=print) -> int:
    """Prune after an index rebuild, without creating a store that is not there."""
    store = connect()
    if store is None:
        return 0
    try:
        # An upgraded install can still hold the old EffNet schema; the tables the
        # prune asks about may not exist yet. Ensuring here is idempotent and keeps
        # the rebuild from failing before the guard can run.
        feature_queries.ensure_schema(store)
        return prune(index_conn, store, log=log)
    finally:
        store.close()

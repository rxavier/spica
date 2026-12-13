"""Track tags: store the Spotify-style attributes the tagger computes.

The tagger reads features the store already has -- the 377 low-level descriptors
and the 133 vector means -- so the whole library can be tagged without touching
audio. The table is versioned separately from the
feature contract: a new tagger re-tags, nothing else.
"""

from __future__ import annotations

import time
from pathlib import Path

import numpy as np

from . import config
from .features import VEC
from .queries import features as feature_queries
from .queries import tags as tag_queries


def current_version(directory: str | Path | None = None) -> str:
    """The tag version of the installed tagger: its artifacts' model id."""
    from . import tagger as tagger_module

    return f"rxavier/spica-tagger/{tagger_module.model_id(directory or config.TAGGER_DIR)}"


def current_version_or_none(directory: str | Path | None = None) -> str | None:
    """The version, or None when no tagger is installed yet."""
    try:
        return current_version(directory)
    except (OSError, ValueError):
        return None
INSTRUMENTAL_MAX = 0.8
TARGETS = tag_queries.TARGETS
TARGET = {name: index for index, name in enumerate(TARGETS)}


def save(conn, track_id: str, values: np.ndarray,
         version: str | None = None) -> None:
    version = version or current_version()
    tags = np.asarray(values, dtype=np.float32).reshape(-1)
    if len(tags) != len(TARGETS):
        raise ValueError(f"expected {len(TARGETS)} tags, got {len(tags)}")
    tag_queries.insert(conn, (track_id, version, *[float(v) for v in tags],
                              int(time.time())))


def instrumental(values: np.ndarray | None) -> bool:
    """Whether a track clears the fixed instrumental cutoff."""
    return bool(values is not None
                and float(values[TARGET["instrumentalness"]]) >= INSTRUMENTAL_MAX)


def ensure(conn, tagger, *, version: str | None = None, limit: int | None = None,
           log=print) -> int:
    """Tag every feature row that has no current tags. Cheap; no audio."""
    version = version or current_version()
    rows = tag_queries.pending_rows(conn, version)
    if limit is not None:
        rows = rows[:limit]
    if not rows:
        return 0
    dims = feature_queries.dims(conn, "low")
    vector_dims = feature_queries.dims(conn, VEC)
    done = 0
    for start in range(0, len(rows), 512):
        block = rows[start:start + 512]
        lows = [np.frombuffer(row["lowlevel"], dtype=np.float32) for row in block]
        vectors = [np.frombuffer(row["vectors"], dtype=np.float32) for row in block]
        matrix = np.stack([tagger.select(low, dims, vec, vector_dims)
                           for low, vec in zip(lows, vectors)])
        values = tagger.score(matrix)
        now = int(time.time())
        tag_queries.insert_many(conn, [
            (row["track_id"], version, *[float(v) for v in tags], now)
            for row, tags in zip(block, values)
        ])
        done += len(block)
    log(f"tagger: tagged {done} track(s)")
    return done


__all__ = ["INSTRUMENTAL_MAX", "TARGETS", "TARGET", "save",
           "instrumental", "ensure", "current_version", "current_version_or_none"]

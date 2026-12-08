"""Track tags: store the Spotify-style attributes the tagger computes.

The tagger needs only the 377 low-level descriptors already in the feature store,
so the whole library can be tagged without touching audio. The table is versioned
separately from the feature contract: a new tagger re-tags, nothing else.
"""

from __future__ import annotations

import time

import numpy as np

from .queries import features as feature_queries
from .queries import tags as tag_queries

VERSION = "rxavier/spica-tagger/1"
INSTRUMENTAL_MAX = 0.8
TARGETS = tag_queries.TARGETS
TARGET = {name: index for index, name in enumerate(TARGETS)}
# The seven axes the console exposes. liveness and tempo are the two the tagger
# documents as weak; loudness is dB rather than a 0-1 score, but it is reliable.
RELIABLE_TARGETS = (
    "valence", "energy", "danceability", "instrumentalness",
    "acousticness", "speechiness", "loudness",
)


def save(conn, track_id: str, values: np.ndarray, version: str = VERSION) -> None:
    tags = np.asarray(values, dtype=np.float32).reshape(-1)
    if len(tags) != len(TARGETS):
        raise ValueError(f"expected {len(TARGETS)} tags, got {len(tags)}")
    tag_queries.insert(conn, (track_id, version, *[float(v) for v in tags],
                              int(time.time())))


def instrumental(values: np.ndarray | None) -> bool:
    """Whether a track clears the fixed instrumental cutoff."""
    return bool(values is not None
                and float(values[TARGET["instrumentalness"]]) >= INSTRUMENTAL_MAX)


def ensure(conn, tagger, *, version: str = VERSION, limit: int | None = None,
           log=print) -> int:
    """Tag every feature row that has no current tags. Cheap; no audio."""
    rows = tag_queries.pending_rows(conn, version)
    if limit is not None:
        rows = rows[:limit]
    if not rows:
        return 0
    dims = feature_queries.dims(conn, "low")
    done = 0
    for start in range(0, len(rows), 512):
        block = rows[start:start + 512]
        lows = [np.frombuffer(row["lowlevel"], dtype=np.float32) for row in block]
        matrix = np.stack([tagger.select(low, dims) for low in lows])
        values = tagger.score(matrix)
        now = int(time.time())
        tag_queries.insert_many(conn, [
            (row["track_id"], version, *[float(v) for v in tags], now)
            for row, tags in zip(block, values)
        ])
        done += len(block)
    log(f"tagger: tagged {done} track(s)")
    return done


__all__ = ["VERSION", "INSTRUMENTAL_MAX", "TARGETS", "TARGET", "RELIABLE_TARGETS",
           "save", "instrumental", "ensure"]

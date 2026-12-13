"""Caches for the picker: labels, station rows, the feature store and the ranker.

Each has its own invalidation key. The index-backed caches key on the index mtime
(or the station object for five seconds), the feature store is re-read on a 60-second
interval, and the ranker is loaded once per process.

The feature store is optional at every step: a missing file, an old schema or a
missing checkpoint makes :meth:`embeddings` return None, and the picker falls back
to the guarded random draw instead of failing a station.
"""

from __future__ import annotations

import sqlite3
import time

from .. import config, features, navidrome, rules
from .. import genres as genres_module
from .. import ranker as ranker_module
from .. import tags as tag_store
from ..queries import tags as tag_queries
from ..queries import tracks as track_queries
from . import penalties, shape

_warned: set[str] = set()


def _warn(what: str, exc: Exception) -> None:
    if what in _warned:
        return
    _warned.add(what)
    print(f"{what}: {exc}", flush=True)


class LibraryCaches:
    def __init__(self, conn: sqlite3.Connection) -> None:
        self.conn = conn
        self._labels_cache = None
        self._matcher_cache = None
        self._rows_cache = None
        self._era_cache = None
        self._duration_cache = None
        self._shape_cache = None
        self._feature_conn = None
        self._feature_at: float | None = None
        self._embeddings = None
        self._embeddings_at = None
        self._tags = None
        self._tags_at = None
        self._bpm = None
        self._bpm_at = None
        self._transition_scale_cache = None
        self._model: str | None = None
        self._ranker = None

    # --------------------------------------------------------------- index

    def index_stamp(self) -> int | None:
        try:
            return (config.STATE_DIR / "index.db").stat().st_mtime_ns
        except OSError:
            return None

    def labels_by_track(self) -> dict[str, list[str]]:
        stamp = self.index_stamp()
        if self._labels_cache is not None and self._labels_cache[0] == stamp:
            return self._labels_cache[1]
        data = navidrome.labels_by_track(self.conn)
        self._labels_cache = (stamp, data)
        return data

    def matcher(self, station: config.Station):
        try:
            aliases = genres_module.alias_path().stat().st_mtime_ns
        except OSError:
            aliases = None
        key = (station, self.index_stamp(), aliases)
        if self._matcher_cache is not None and self._matcher_cache[0] == key:
            return self._matcher_cache[1]
        ok = rules.station_matcher(self.conn, station, self.labels_by_track())
        self._matcher_cache = (key, ok)
        return ok

    def station_state(self, station: config.Station | None) -> tuple[list, bool]:
        if station is None:
            return track_queries.playable_tracks(self.conn), False
        now = time.monotonic()
        if (self._rows_cache is not None and self._rows_cache[0] is station
                and now - self._rows_cache[1] < 5.0):
            return self._rows_cache[2], self._rows_cache[3]
        rows, fallback = rules.station_match(
            self.conn, station, matcher=self.matcher(station))
        self._rows_cache = (station, now, rows, fallback)
        return rows, fallback

    def station_rows(self, station: config.Station | None) -> list:
        return self.station_state(station)[0]

    def era_buckets(self, station: config.Station):
        """Equal-population year buckets over the station's own eligible rows."""
        key = (station, self.index_stamp())
        if self._era_cache is not None and self._era_cache[0] == key:
            return self._era_cache[1]
        buckets = penalties.era_buckets(self.station_rows(station))
        self._era_cache = (key, buckets)
        return buckets

    def duration_cdf(self, station: config.Station) -> penalties.DurationCDF:
        """The station's own duration distribution, for the soft chain rule."""
        key = (station, self.index_stamp())
        if self._duration_cache is not None and self._duration_cache[0] == key:
            return self._duration_cache[1]
        rows = self.station_rows(station) or track_queries.playable_tracks(self.conn)
        cdf = penalties.duration_cdf(rows)
        self._duration_cache = (key, cdf)
        return cdf

    def station_shape(self, station: config.Station) -> shape.Shape:
        """The station's counts and the windows derived from them."""
        key = (station, self.index_stamp())
        if self._shape_cache is not None and self._shape_cache[0] == key:
            return self._shape_cache[1]
        rows = self.station_rows(station) or track_queries.playable_tracks(self.conn)
        value = shape.of(rows)
        self._shape_cache = (key, value)
        return value

    # ------------------------------------------------------------- features

    def feature_store(self):
        """The read-only feature store, reopened at most once a minute."""
        if not config.ANALYSIS:
            return None
        now = time.monotonic()
        if self._feature_conn is None or now - (self._feature_at or 0.0) > 60:
            if self._feature_conn is not None:
                try:
                    self._feature_conn.close()
                except Exception:  # noqa: BLE001 - best effort
                    pass
            self._feature_at = now
            try:
                self._feature_conn = features.connect(readonly=True)
            except Exception as exc:  # noqa: BLE001
                _warn("analysis", exc)
                self._feature_conn = None
        return self._feature_conn

    def model(self) -> str | None:
        """The installed ranker's id; a swap drops the caches keyed by the old one."""
        if not config.ANALYSIS:
            return None
        try:
            current = ranker_module.model_id(config.RANKER_DIR)
        except OSError:
            return None
        if current != self._model:
            if self._model is not None:
                # A new revision: the loaded model and its embeddings are stale.
                _warn("ranker", f"model changed to {current}; reloading")
                self._ranker = None
                self._embeddings = None
            self._model = current
        return self._model

    def ranker(self):
        if not config.ANALYSIS:
            return None
        if self.model() is None:
            return None
        if self._ranker is None:
            try:
                self._ranker = ranker_module.Ranker.load(config.RANKER_DIR)
            except Exception as exc:  # noqa: BLE001
                _warn("ranker", exc)
                return None
        return self._ranker

    def embeddings(self):
        """Every current embedding, reloaded at most once a minute.

        The analysis store commits one row at a time, so its mtime changes on every
        track during a backfill; keying the cache on that reloaded every vector on
        nearly every pick.
        """
        store = self.feature_store()
        model = self.model()
        if store is None or model is None:
            return None
        now = time.monotonic()
        if self._embeddings is None or now - (self._embeddings_at or 0.0) > 60:
            try:
                self._embeddings = features.embeddings(store, model)
            except Exception as exc:  # noqa: BLE001 - an old schema falls back
                _warn("analysis", exc)
                return None
            self._embeddings_at = now
        return self._embeddings

    def tags(self):
        """Tag rows for the current tagger, reloaded at most once a minute."""
        store = self.feature_store()
        if store is None:
            return {}
        now = time.monotonic()
        if self._tags is None or now - (self._tags_at or 0.0) > 60:
            try:
                version = tag_store.current_version_or_none()
                self._tags = (tag_queries.by_track(store, version)
                              if version else {})
            except Exception as exc:  # noqa: BLE001 - an old schema falls back
                _warn("tags", exc)
                return {}
            self._tags_at = now
        return self._tags

    def bpm(self) -> dict[str, float]:
        """The extractor's BPM per track, reloaded at most once a minute."""
        store = self.feature_store()
        if store is None:
            return {}
        now = time.monotonic()
        if self._bpm is None or now - (self._bpm_at or 0.0) > 60:
            try:
                self._bpm = features.scalar_by_track(store, "ll_rhythm_bpm")
            except Exception as exc:  # noqa: BLE001 - an old schema falls back
                _warn("bpm", exc)
                return {}
            self._bpm_at = now
        return self._bpm

    def transition_scale(self, station: config.Station) -> penalties.TransitionScale:
        """The station's per-axis IQRs for the transition penalty."""
        key = (station, self.index_stamp())
        now = time.monotonic()
        if (self._transition_scale_cache is not None
                and self._transition_scale_cache[0] == key
                and now - self._transition_scale_cache[1] < 60):
            return self._transition_scale_cache[2]
        rows = self.station_rows(station) or track_queries.playable_tracks(self.conn)
        scale = penalties.transition_scale(rows, self.tags(), self.bpm())
        self._transition_scale_cache = (key, now, scale)
        return scale

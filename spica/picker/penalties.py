"""Score penalties for recently repeated genres, years and artists.

Three independent station toggles. When one is on, every candidate's ranker
logit is reduced by its recent repetition, one shape for all three axes:

    penalty = min(CAP, ramp(axis) × weighted_count_in_window(key))

The count is weighted by recency: the most recent pick has weight 1, and a pick
``age`` positions back has weight ``0.5 ** (age / half_life)``. The half-life and
the window are the station's shape; weights are normalised so the window sums to
its length, which keeps the scale for an evenly spread history while making a
recent run hit much harder.

The ramp is the logit cost of one recent airing and the only per-axis constant;
the cap is shared. Genre and year ramp at the cap over the station's repeat
window, so a genre or era pays the cap only when it fills the window. The artist
ramp is the cap over eight airings; the hard artist guard spaces an artist by the
station's artist window, so the count inside the repeat window stays bounded and
the axis stays linear instead of flattening into a ban. The first repeat costs
something on every axis, artists included: the artist last aired just outside the
guard is exactly the rotation question the penalty is there to answer.

The cap is not decorative: the guard ladder zeroes the artist window when the
library is nearly exhausted, and without it the penalty would run to the window
length.

The artist key is the guard's key — album artist, normalised — so a repeat the
picker already treats as "the same artist" is the repeat that gets penalised.

The track axis is not a station toggle. It looks over twice the hard track ban.
The hard guard means at most one airing of a track can sit inside that soft
window, at its far edge, so the nominal cap-over-four ramp is really a ~1.6
logit nudge when the song is released. It exists so a song does not return the
moment the hard guard lets it.

Nothing is removed and no seats are reserved: the ranker still decides, and the
hard guards (the station's track and artist windows, album adjacency) are unchanged.
The year axis uses equal-population buckets of the station's own years, not
calendar decades, so a small or narrow library still gets meaningful slices.

The chain rule is not a station toggle: a candidate in the station's shortest
duration decile pays a logit penalty when the track on air is in that tail. Two
fragments do not chain, but a short-form station's ordinary two-minute songs are not
fragments just because they are short.
"""

from __future__ import annotations

import bisect
import math
from collections import Counter
from dataclasses import dataclass

import numpy as np

from .. import navidrome
from .. import tags as tag_store
from ..queries import tracks as track_queries

# Defaults for direct callers. The picker passes the station shape's own
# repeat window and half-life, so these are not the station's policy.
REPEAT_WINDOW = 40
# Recency half-life in picks: a pick this many positions back counts half as
# much as the newest one. Weights are normalised back to the window length so an
# evenly spread history keeps its scale.
RECENCY_HALF_LIFE = 12

# One cap, one shape, one ramp per axis. The genre and year ramps spread the cap
# over the station's repeat window; the artist ramp is the cap over eight airings,
# and the track ramp is nominally the cap over four. Those two are fixed because
# the hard guards already bound their counts: the artist guard spaces airings, and
# the track guard lets only one airing sit in the soft window, so the track axis
# tops out near 1.6 logits in normal operation. The ranker's logits spread roughly
# 3 over the top 32 candidates, so the cap is meaningful without swamping them.
CAP = 8.0
RAMP = {
    "artist": CAP / 8,
    "track": CAP / 4,
}

BUCKETS = 10

# Transition penalty: a convex weighted distance over five axes, scaled by the
# station's own interquartile range. A jump inside 0.75 IQR is free; beyond that
# each axis contributes its excess and the weighted sum is scaled to the cap.
# Energy carries 0.4 of the weight; valence and the added axes split the rest
# because they are noisier or correlated with energy/valence.
TRANSITION_WEIGHT = 8.0
TRANSITION_DEADBAND = 0.75
TRANSITION_AXES = (
    ("energy", 0.4),
    ("valence", 0.2),
    ("acousticness", 0.15),
    ("danceability", 0.15),
    ("bpm", 0.1),
)
TAG_SCALE_FLOOR = 0.05
BPM_SCALE_FLOOR = 0.05

# The soft chain rule. "Short" is a station-relative tail, not a fixed number of
# seconds: a short-form station's 130s songs are normal, a long-form station's 140s
# interlude is not. A candidate in the station's bottom CHAIN_QUANTILE of durations
# pays a penalty when the track on air is in the same tail. Eight is the transition
# penalty's scale: enough to move a fragment off the top of a normal ranking without
# swamping a candidate that is clearly better.
CHAIN_QUANTILE = 0.10
CHAIN_WEIGHT = 8.0


def effective_year(row) -> int:
    """The same year the model sees: the MusicBrainz first release, then the album."""
    keys = row.keys() if hasattr(row, "keys") else ()
    mbz = row["mbz_year"] if "mbz_year" in keys else 0
    album = row["year"] if "year" in keys else 0
    return int(mbz or 0) or int(album or 0)


def effective_artist(row) -> str:
    """The guard's artist key: the album artist, normalised.

    ``memory.guards`` blocks on this key, so counting on it too means a track
    credited to "X feat. Y" is a repeat of X, not a new artist. A row with
    neither name key has no identity to count.
    """
    keys = row.keys() if hasattr(row, "keys") else ()
    name = ((row["album_artist"] if "album_artist" in keys else "")
            or (row["artist"] if "artist" in keys else ""))
    return navidrome.name_key(str(name or ""))


def axis_penalty(axis: str, count: float, window: int = REPEAT_WINDOW) -> float:
    """The logit cost of a recency-weighted count of airings on ``axis``.

    The genre and year ramps spread the cap over the station's repeat window, so
    a bucket filling that window reaches the cap. The artist ramp stays at eight
    airings; the track ramp is nominally the cap over four, but the hard track
    guard means only one airing can be inside the soft window, so the practical
    cost is about 1.6 logits. Both are meant to be a gentle nudge, not a ban.
    """
    ramp = RAMP.get(axis, CAP / max(1, window))
    return min(CAP, ramp * count)


@dataclass(frozen=True)
class EraBuckets:
    """Upper edges of equal-population year buckets; 0 = the lowest years."""

    edges: tuple[int, ...] = ()

    def of(self, year: int) -> int | None:
        if year <= 0 or not self.edges:
            return None
        return bisect.bisect_left(self.edges, year)

    def __bool__(self) -> bool:
        return bool(self.edges)


def era_buckets(rows, count: int = BUCKETS) -> EraBuckets:
    """Ten buckets over the station's known years, each holding about a tenth."""
    years = []
    for row in rows:
        year = effective_year(row)
        if year > 0:
            years.append(year)
    if not years:
        return EraBuckets()
    years.sort()
    edges = []
    for i in range(1, count):
        index = min(len(years) - 1, max(0, int(round(i * len(years) / count)) - 1))
        edges.append(years[index])
    return EraBuckets(tuple(sorted(set(edges))))


@dataclass(frozen=True)
class DurationCDF:
    """The sorted durations of a station's eligible tracks."""

    durations: tuple[int, ...] = ()

    def percentile(self, duration) -> float:
        """Where a duration sits in the station, ties counted at their midpoint.

        A block of identical durations larger than the decile has its midpoint past
        Q, so none of them is short: nothing is shorter than anything.
        """
        value = int(duration or 0)
        if value <= 0 or not self.durations:
            return 1.0
        left = bisect.bisect_left(self.durations, value)
        right = bisect.bisect_right(self.durations, value)
        return (left + right) / (2 * len(self.durations))

    def shortness(self, duration) -> float:
        """How far into the station's shortest tail: 1 at the bottom, 0 at Q."""
        rank = self.percentile(duration)
        return max(0.0, (CHAIN_QUANTILE - rank) / CHAIN_QUANTILE)

    def __bool__(self) -> bool:
        return bool(self.durations)


def duration_cdf(rows) -> DurationCDF:
    """The station's own duration distribution; unknown durations are ignored."""
    values = []
    for row in rows:
        value = int(row["duration"] or 0)
        if value > 0:
            values.append(value)
    return DurationCDF(tuple(sorted(values)))


@dataclass(frozen=True)
class TransitionScale:
    """The station's per-axis IQRs, in the axes' own units."""

    energy: float = 0.30
    valence: float = 0.32
    acousticness: float = 0.34
    danceability: float = 0.20
    bpm: float = 0.42


def _iqr(values, floor: float) -> float | None:
    if len(values) < 8:
        return None
    low, high = np.percentile(values, [25, 75])
    return max(floor, float(high - low))


def transition_scale(rows, tag_map, bpm_map) -> TransitionScale:
    """The station's per-axis IQRs, with floors and global defaults."""
    tags = {name: [] for name in
            ("energy", "valence", "acousticness", "danceability")}
    bpm: list[float] = []
    for row in rows:
        track_id = row["id"]
        values = tag_map.get(track_id)
        if values is not None:
            for name in tags:
                tags[name].append(float(values[tag_store.TARGET[name]]))
        value = float(bpm_map.get(track_id) or 0.0)
        if value > 0.0:
            bpm.append(math.log2(value))
    default = TransitionScale()
    return TransitionScale(
        energy=_iqr(tags["energy"], TAG_SCALE_FLOOR) or default.energy,
        valence=_iqr(tags["valence"], TAG_SCALE_FLOOR) or default.valence,
        acousticness=(_iqr(tags["acousticness"], TAG_SCALE_FLOOR)
                      or default.acousticness),
        danceability=(_iqr(tags["danceability"], TAG_SCALE_FLOOR)
                      or default.danceability),
        bpm=_iqr(bpm, BPM_SCALE_FLOOR) or default.bpm,
    )


def enabled(station) -> tuple[str, ...]:
    """The toggles that are on, in a stable order."""
    axes = []
    if station.penalize_genre:
        axes.append("genre")
    if station.penalize_year:
        axes.append("year")
    if station.penalize_artist:
        axes.append("artist")
    return tuple(axes)


def recent_counts(lib, track_ids, buckets: EraBuckets,
                  half_life: float = RECENCY_HALF_LIFE) -> dict[str, Counter]:
    """Recency-weighted genre/year bucket/artist counts in the recent picked ids.

    ``track_ids`` is oldest first, as it comes from the play ledger. The newest
    pick has weight 1 and a pick ``age`` positions back has weight
    ``0.5 ** (age / half_life)``; weights are normalised so the window still sums
    to ``len(ids)``. A missing row contributes nothing, but its slot still counts
    in the normalisation, so the scale does not jump when the index loses a track.
    """
    ids = [str(track_id) for track_id in track_ids if track_id]
    if ids:
        ages = np.arange(len(ids) - 1, -1, -1, dtype=np.float32)
        raw = np.power(0.5, ages / max(1.0, half_life), dtype=np.float32)
        weights = raw * (len(ids) / float(raw.sum()))
    else:
        weights = np.empty(0, dtype=np.float32)
    rows = track_queries.tracks_by_ids(
        lib.conn, ids, "id, genre, year, mbz_year, album_artist, artist")
    by_id = {row["id"]: row for row in rows}
    genres: Counter = Counter()
    years: Counter = Counter()
    artists: Counter = Counter()
    for track_id, weight in zip(ids, weights):
        row = by_id.get(track_id)
        if row is None:
            continue
        w = float(weight)
        genre = str(row["genre"] or "")
        if genre:
            genres[genre] += w
        era = buckets.of(effective_year(row))
        if era is not None:
            years[era] += w
        artist = effective_artist(row)
        if artist:
            artists[artist] += w
    return {"genre": genres, "year": years, "artist": artists}


def track_counts(track_ids, half_life: float = RECENCY_HALF_LIFE) -> Counter:
    """Recency-weighted counts of the picked track ids themselves.

    The track axis looks over twice the hard track ban, so the first repeat after
    the hard guard releases a track still pays a soft cost. No index lookup is
    needed: the key is the id, not a row's artist or year.
    """
    ids = [str(track_id) for track_id in track_ids if track_id]
    if not ids:
        return Counter()
    ages = np.arange(len(ids) - 1, -1, -1, dtype=np.float32)
    raw = np.power(0.5, ages / max(1.0, half_life), dtype=np.float32)
    weights = raw * (len(ids) / float(raw.sum()))
    counts: Counter = Counter()
    for track_id, weight in zip(ids, weights):
        counts[track_id] += float(weight)
    return counts


def track_penalty_for_rows(rows, counts: Counter,
                           window: int = REPEAT_WINDOW) -> np.ndarray:
    """One additive logit penalty per candidate for a recently aired track."""
    penalty = np.zeros(len(rows), dtype=np.float64)
    if not counts:
        return penalty
    for i, row in enumerate(rows):
        count = counts.get(str(row["id"] or ""), 0.0)
        if count:
            penalty[i] = axis_penalty("track", count, window)
    return penalty


def penalty_for_rows(rows, counts: dict[str, Counter], buckets: EraBuckets,
                     axes: tuple[str, ...],
                     window: int = REPEAT_WINDOW) -> np.ndarray:
    """One additive logit penalty per candidate row."""
    penalty = np.zeros(len(rows), dtype=np.float64)
    if not axes:
        return penalty
    for i, row in enumerate(rows):
        if "genre" in axes:
            genre = str(row["genre"] or "")
            if genre:
                penalty[i] += axis_penalty("genre", counts["genre"].get(genre, 0), window)
        if "year" in axes:
            era = buckets.of(effective_year(row))
            if era is not None:
                penalty[i] += axis_penalty("year", counts["year"].get(era, 0), window)
        if "artist" in axes:
            artist = effective_artist(row)
            if artist:
                penalty[i] += axis_penalty("artist", counts["artist"].get(artist, 0), window)
    return penalty


def chain_penalty(rows, cdf: DurationCDF, last_duration, *,
                  weight: float = CHAIN_WEIGHT) -> np.ndarray:
    """One additive logit penalty per row for a short track after a short one."""
    penalty = np.zeros(len(rows), dtype=np.float64)
    if not cdf:
        return penalty
    previous = cdf.shortness(last_duration)
    if previous <= 0.0:
        return penalty
    for i, row in enumerate(rows):
        penalty[i] = weight * previous * cdf.shortness(row["duration"])
    return penalty


def transition_penalty(rows, tag_map, bpm_map, scale: TransitionScale,
                       recent_ids, *, weight: float = TRANSITION_WEIGHT,
                       deadband: float = TRANSITION_DEADBAND,
                       axes=TRANSITION_AXES) -> np.ndarray:
    """One additive logit penalty per row for a jump from the last aired track.

    Each axis is measured in the station's own IQRs. Movement inside ``deadband``
    IQRs is free; beyond that the excesses are summed with their axis weights and
    scaled to ``weight``. A missing tag or BPM only drops that axis, not the whole
    candidate.
    """
    penalty = np.zeros(len(rows), dtype=np.float64)
    if scale is None:
        return penalty
    last_tags = None
    last_bpm = 0.0
    for track_id in reversed(list(recent_ids)):
        tags = tag_map.get(track_id)
        bpm = float(bpm_map.get(track_id) or 0.0)
        if tags is not None or bpm > 0.0:
            last_tags, last_bpm = tags, bpm
            break
    if last_tags is None and last_bpm <= 0.0:
        return penalty
    axis_weights = dict(axes)
    for i, row in enumerate(rows):
        tags = tag_map.get(row["id"])
        bpm = float(bpm_map.get(row["id"]) or 0.0)
        cost = 0.0
        if tags is not None and last_tags is not None:
            for axis, axis_weight in axes:
                if axis == "bpm":
                    continue
                index = tag_store.TARGET.get(axis)
                axis_scale = float(getattr(scale, axis, 0.0))
                if index is None or axis_scale <= 0.0:
                    continue
                delta = abs(float(tags[index]) - float(last_tags[index]))
                excess = max(0.0, delta / axis_scale - deadband)
                cost += axis_weight * excess
        if bpm > 0.0 and last_bpm > 0.0 and scale.bpm > 0.0:
            # Fold to the nearest octave: AB sometimes counts half- or double-time,
            # and 88 vs 156 is the same pulse, not a 1.77x tempo jump.
            delta = abs(math.log2(bpm) - math.log2(last_bpm))
            delta = abs(delta - round(delta))
            excess = max(0.0, delta / scale.bpm - deadband)
            cost += axis_weights.get("bpm", 0.5) * excess
        penalty[i] = min(weight, weight * cost)
    return penalty


__all__ = ["CAP", "CHAIN_QUANTILE", "CHAIN_WEIGHT", "DurationCDF", "RAMP",
           "REPEAT_WINDOW", "RECENCY_HALF_LIFE", "EraBuckets", "chain_penalty",
           "duration_cdf", "effective_artist", "axis_penalty", "effective_year",
           "era_buckets", "enabled", "recent_counts", "penalty_for_rows",
           "transition_penalty", "transition_scale", "TransitionScale",
           "track_counts", "track_penalty_for_rows"]

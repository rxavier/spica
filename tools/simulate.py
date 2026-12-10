"""Simulate the picker autoregressively: pick one, append it, pick the next.

This is the exact production path — the same station rules, the same live guards, the
same ranker and top-k — with two differences: the history is a list this program
appends to instead of the play ledger, and nothing airs. That makes it the test for
"does the station circle back to the same sound?", with the artist guard still doing
its job.

Run it against a real deployment (features must be backfilled):

    SPICA_STATE=/path/to/state SPICA_CONFIG=/path/to/config \
        uv run python -m tools.simulate --station example --steps 200

Useful comparisons: ``--mode topk --k 8`` (tight) vs ``--k 64`` (looser),
``--mode argmax`` (deterministic), ``--penalize-genre`` / ``--penalize-year`` /
``--penalize-artist``, ``--exclude-instrumental`` and ``--penalize-transition``.
The ``--min-p`` / ``--xtc-*`` switches prototype LLM-style samplers over the same
pool; they are simulation-only and never touch the production path.
``--json`` prints the numbers for a notebook.
"""

from __future__ import annotations

import argparse
import json
import math
import random
from collections import Counter
from dataclasses import replace

import numpy as np

from spica import config, queue, store
from spica.picker import penalties, rank
from spica.picker.library import Library
from spica.queries import tracks as track_queries


class Sampler:
    """min-p pool shaping, installed over `rank` for one simulation run only.

    ``min_p`` keeps the candidates whose softmax mass is at least that fraction of
    the best one, so the pool adapts to how decisive the ranking is instead of
    stopping at a fixed k. The production picker never sees this; it exists to
    compare against the fixed top-k in this tool.
    """

    def __init__(self, *, min_p: float = 0.0, pool: int = 64) -> None:
        self.min_p = max(0.0, min_p)
        self.pool = max(1, pool)
        self.seats: list[int] = []
        self.pool_sizes: list[int] = []
        self._top_candidates = rank.top_candidates
        self._draw = rank._draw

    def reset(self) -> None:
        self.seats.clear()
        self.pool_sizes.clear()

    def __enter__(self):
        rank.top_candidates = self.top_candidates
        rank._draw = self.draw
        return self

    def __exit__(self, *exc):
        rank.top_candidates = self._top_candidates
        rank._draw = self._draw
        return False

    def top_candidates(self, scores, station, rows=None, rng=None, artists=None):
        if rows is None or station.pick_mode != "topk":
            return self._top_candidates(scores, station, rows=rows, rng=rng,
                                        artists=artists)
        # A wide, deduped pool: min-p needs the alternatives the fixed k throws away.
        # The seat draw still applies, so min-p is exercised on the production pool.
        return rank._diverse(scores, rows, min(self.pool, len(scores)), rng=rng,
                             artists=artists)

    def draw(self, scores, top, station, rng):
        original = top
        if len(top) <= 1:
            return int(top[0])
        logits = scores[top].astype(np.float64)
        logits -= logits.max()
        weights = np.exp(logits / max(float(station.pick_temperature), 0.05))
        weights /= weights.sum()
        if self.min_p:
            keep = weights >= self.min_p * weights.max()
            top, weights = top[keep], weights[keep]
        # Draw through the production sampler so the softmax cannot drift from it.
        chosen = self._draw(scores, top, station, rng)
        self.pool_sizes.append(len(top))
        self.seats.append(int(np.flatnonzero(original == chosen)[0]) + 1)
        return chosen



def _cos(a: np.ndarray, b: np.ndarray) -> float:
    na, nb = float(np.linalg.norm(a)), float(np.linalg.norm(b))
    return float(np.dot(a, b) / (na * nb)) if na and nb else 0.0


def _entropy(counts: Counter) -> float:
    total = sum(counts.values())
    if not total:
        return 0.0
    return -sum((n / total) * math.log2(n / total) for n in counts.values() if n)


def _gaps(sequence: list[str]) -> tuple[int | None, int]:
    """Smallest gap between two occurrences, and how many repeats are inside it."""
    last: dict[str, int] = {}
    smallest: int | None = None
    for i, key in enumerate(sequence):
        if key in last:
            gap = i - last[key]
            smallest = gap if smallest is None else min(smallest, gap)
        last[key] = i
    return smallest, len(sequence) - len(set(sequence))


class _NullSampler:
    """The production sampler: entering it changes nothing."""

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


def simulate(station, steps: int, *, seed: int, start: list[str] | None = None,
             lib: Library | None = None, sampler: Sampler | None = None,
             escape: bool = False, chain: bool = True):
    lib = lib or Library(store.conn())
    rng = random.Random(seed)
    embeddings = lib.caches.embeddings()
    if embeddings is None:
        raise SystemExit("no embeddings: run the analysis job first")

    history: list[dict] = []
    if start:
        history = [{"id": track_id} for track_id in start]
    else:
        history = [dict(entry) for entry in queue.recent(station, rank.CONTEXT)]

    picks = []
    with sampler or _NullSampler():
        for _ in range(steps):
            pick = rank.pick_next(lib, station, rng=rng, history=history, queued=[],
                                  escape=escape, chain=chain)
            if pick is None:
                break
            picks.append(pick)
            history.append({"id": pick.track.id})

    ids = [pick.track.id for pick in picks]
    artists = lib.artists_by_ids(ids) if ids else {}
    labels = lib.caches.labels_by_track()
    durations = {
        row["id"]: int(row["duration"] or 0) for row in track_queries.tracks_by_ids(
            lib.conn, ids, "id, duration")
    }
    cdf = lib.caches.duration_cdf(station)
    short = [cdf.shortness(durations.get(track_id, 0)) > 0.0 for track_id in ids]
    short_after_short = sum(1 for a, b in zip(short, short[1:]) if a and b)

    def primary(track_id: str) -> str:
        hit = labels.get(track_id) or []
        return hit[0] if hit else ""

    primary_labels = [primary(track_id) for track_id in ids]
    station_rows = lib.station_rows(station)
    station_labels: Counter = Counter()
    for row in station_rows:
        for label in labels.get(row["id"]) or []:
            station_labels[label] += 1

    vectors = []
    for track_id in ids:
        if track_id in embeddings:
            vectors.append(embeddings.vectors[embeddings.rows[track_id]].astype(np.float32))

    consecutive = [_cos(vectors[i - 1], vectors[i]) for i in range(1, len(vectors))]
    if vectors:
        to_first = [_cos(vectors[0], v) for v in vectors]
    else:
        to_first = []

    def window(values: list[float], lo: int, hi: int) -> float | None:
        chunk = values[lo:hi]
        return round(float(np.mean(chunk)), 3) if chunk else None

    artist_gap, artist_repeats = _gaps([artists.get(track_id, "") for track_id in ids])
    track_gap, track_repeats = _gaps(ids)

    picked_rows = {
        row["id"]: row for row in track_queries.tracks_by_ids(
            lib.conn, ids, "id, genre, year, mbz_year")
    }
    buckets = penalties.era_buckets(lib.station_rows(station))
    genres = Counter(str(picked_rows[tid]["genre"] or "") for tid in ids
                     if tid in picked_rows)
    eras = Counter(buckets.of(penalties.effective_year(picked_rows[tid]))
                   for tid in ids if tid in picked_rows)
    eras.pop(None, None)
    ratios = [pick.score / pick.ceiling for pick in picks
              if pick.score is not None and pick.ceiling]
    penalized = sum(1 for pick in picks if pick.penalties)

    # Longest run of one primary label, and the pick-label distribution.
    streak = best = 0
    previous = None
    for label in primary_labels:
        if label and label == previous:
            streak += 1
            best = max(best, streak)
        else:
            streak = 0
        previous = label

    pick_labels: Counter = Counter()
    for track_id in ids:
        for label in labels.get(track_id) or []:
            pick_labels[label] += 1

    station_shape = lib.caches.station_shape(station)
    return {
        "station": station.id,
        "steps": len(ids),
        "mode": station.pick_mode,
        "k": station.pick_k,
        "temperature": station.pick_temperature,
        "sampler": ({"min_p": sampler.min_p, "pool": sampler.pool}
                    if sampler else None),
        "seed": seed,
        "strategies": dict(Counter(pick.strategy for pick in picks)),
        "chain": chain,
        "short_picks": sum(short),
        "short_after_short": short_after_short,
        "coverage": round(float(np.mean([pick.coverage or 0 for pick in picks])), 3) if picks else 0,
        "distinct_artists": len(set(artists.values())),
        "distinct_tracks": len(set(ids)),
        "artist_min_gap": artist_gap,
        "artist_repeats": artist_repeats,
        "track_min_gap": track_gap,
        "track_repeats": track_repeats,
        "longest_label_streak": best,
        "pick_label_entropy": round(_entropy(pick_labels), 3),
        "station_label_entropy": round(_entropy(station_labels), 3),
        "top_pick_labels": pick_labels.most_common(8),
        "top_station_labels": station_labels.most_common(8),
        "cosine_consecutive": window(consecutive, 0, len(consecutive)),
        "cosine_to_first_head": window(to_first, 0, 10),
        "cosine_to_first_mid": window(to_first, 10, 50),
        "cosine_to_first_tail": window(to_first, 50, len(to_first)),
        "cosine_to_first_last": round(to_first[-1], 3) if to_first else None,
        "penalties": (list(penalties.enabled(station))
                      + (["instrumental"] if station.exclude_instrumental else [])
                      + (["transition"] if station.penalize_transition else [])),
        "penalized_picks": penalized,
        "artist_window": station_shape.artist_window,
        "track_window": station_shape.track_window,
        "repeat_window": station_shape.repeat_window,
        "half_life": station_shape.half_life,
        "top_genres": genres.most_common(6),
        "top_eras": eras.most_common(6),
        "score_ratio": round(sum(ratios) / len(ratios), 3) if ratios else None,
        "seats": [next((i + 1 for i, c in enumerate(pick.top or [])
                        if c["id"] == pick.track.id), None) for pick in picks],
        "picks": ids,
    }


def report(result: dict) -> str:
    sampler = result.get("sampler")
    shaped = f" [min-p {sampler['min_p']} pool {sampler['pool']}]" if sampler else ""
    lines = [
        f"station {result['station']}: {result['steps']} picks, "
        f"{result['mode']} k={result['k']} T={result['temperature']}{shaped} "
        f"seed={result['seed']}",
        f"  strategies {result['strategies']}  coverage {result['coverage']}",
        f"  {result['distinct_tracks']} tracks, {result['distinct_artists']} artists",
        f"  short picks {result['short_picks']}, short-after-short "
        f"{result['short_after_short']} (chain {'on' if result['chain'] else 'off'})",
        f"  artist: min gap {result['artist_min_gap']}, {result['artist_repeats']} repeats"
        f"  | track: min gap {result['track_min_gap']}, {result['track_repeats']} repeats",
        f"  label entropy: picks {result['pick_label_entropy']} vs station "
        f"{result['station_label_entropy']}; longest same-label streak "
        f"{result['longest_label_streak']}",
        f"  top pick labels: {result['top_pick_labels']}",
        f"  station labels: {result['top_station_labels']}",
        f"  cosine: consecutive {result['cosine_consecutive']}, "
        f"head {result['cosine_to_first_head']} mid {result['cosine_to_first_mid']} "
        f"tail {result['cosine_to_first_tail']} last {result['cosine_to_first_last']}",
        f"  windows: artist {result['artist_window']} / track "
        f"{result['track_window']} / repeat {result['repeat_window']} "
        f"(half-life {result['half_life']})",
        f"  penalties: {', '.join(result['penalties']) or 'off'} "
        f"applied {result['penalized_picks']}/{result['steps']}",
        f"  genres {result['top_genres']}  eras {result['top_eras']}  "
        f"score ratio {result['score_ratio']}",
    ]
    return "\n".join(lines)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--station", required=True)
    parser.add_argument("--steps", type=int, default=200)
    parser.add_argument("--seed", type=int, default=0)
    parser.add_argument("--mode", choices=("topk", "argmax"))
    parser.add_argument("--k", type=int)
    parser.add_argument("--temperature", type=float)
    parser.add_argument("--penalize-genre", action="store_true")
    parser.add_argument("--penalize-year", action="store_true")
    parser.add_argument("--penalize-artist", action="store_true")
    parser.add_argument("--exclude-instrumental", action="store_true")
    parser.add_argument("--penalize-transition", action="store_true")
    parser.add_argument("--year-escape", dest="escape", action="store_true",
                        help="apply the hard year-escape guard")
    parser.add_argument("--no-chain", action="store_true",
                        help="turn the soft short-track chain penalty off")
    parser.add_argument("--min-p", type=float, default=0.0,
                        help="keep candidates with at least this share of the top mass")
    parser.add_argument("--pool", type=int, default=64,
                        help="candidates min-p sees (default 64)")
    parser.add_argument("--start", help="comma-separated track ids for the initial context")
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args()

    stations = {station.id: station for station in config.load_stations()}
    if args.station not in stations:
        raise SystemExit(f"no station {args.station!r}; have {sorted(stations)}")
    station = stations[args.station]
    changes = {}
    if args.mode:
        changes["pick_mode"] = args.mode
    if args.k:
        changes["pick_k"] = args.k
    if args.temperature is not None:
        changes["pick_temperature"] = args.temperature
    if args.penalize_genre:
        changes["penalize_genre"] = True
    if args.penalize_year:
        changes["penalize_year"] = True
    if args.penalize_artist:
        changes["penalize_artist"] = True
    if args.exclude_instrumental:
        changes["exclude_instrumental"] = True
    if args.penalize_transition:
        changes["penalize_transition"] = True
    if changes:
        station = replace(station, **changes)

    start = [part.strip() for part in (args.start or "").split(",") if part.strip()]
    sampler = None
    if args.min_p:
        sampler = Sampler(min_p=args.min_p, pool=args.pool)
    result = simulate(station, args.steps, seed=args.seed, start=start or None,
                      sampler=sampler, escape=args.escape, chain=not args.no_chain)
    print(json.dumps(result, indent=2) if args.json else report(result))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

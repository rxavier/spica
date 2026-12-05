"""The pick: score the station's live candidate set and choose one track.

    E  the station's rules (the matcher), cached against the index
    X  on-air + queued + the last 40 plays + the last 12 artists + the last album
    C  E minus X, recomputed at every pick

The context is the last six *aired* tracks, oldest first. The ranker scores every
candidate embedding in chunks and the choice is either the argmax or a sample from
the top k. When the context is empty or too little of C has an embedding, the
station draws uniformly from C: without analysis Spica is random with repeat
guards, not "less good".

The windows relax in a fixed order when C is empty — track window, artist window,
album adjacency, then the whole station — but the on-air and queued exclusions
never relax.
"""

from __future__ import annotations

import random

import numpy as np

from .. import air, config, queue, store
from ..queries import tracks as track_queries
from . import memory, variety
from .schemas import Pick

CONTEXT = 6
LADDER = (
    (memory.TRACK_WINDOW, memory.ARTIST_WINDOW, True),
    (1, memory.ARTIST_WINDOW, True),
    (1, 1, True),
    (1, 1, False),
)


def candidates(lib, station, *, log=None, history=None, queued=None):
    """E minus X, relaxing the windows only when they leave nothing."""
    rows = lib.station_rows(station)
    if not rows:
        # A station whose rules match nothing is on air with the whole library,
        # rather than silent. navidrome.station_match already falls back locally;
        # this covers a genuinely empty index edit.
        rows = track_queries.playable_tracks(lib.conn)
        if log:
            log(f"picker: {station.id} matched nothing; using the whole library")
    for track_window, artist_window, albums in LADDER:
        blocked = memory.guards(lib, station, track_window=track_window,
                                artist_window=artist_window, albums=albums,
                                history=history, queued=queued)
        out = [row for row in rows if blocked.allows(row)]
        if out:
            return out
    return list(rows)


def _context(lib, station, embeddings, history=None, queued=None):
    """The last six played (or simulated) tracks, then anything queued, oldest first.

    Including the queued picks is what keeps planning ahead autoregressive: with
    KEEP_AHEAD=1 there is nothing queued at pick time, but a deeper queue would
    otherwise be scored against a context that ignored the picks already made.
    """
    if embeddings is None:
        return []
    plays = queue.recent(station, CONTEXT) if history is None else list(history)
    ids = [str(entry.get("id") or "") for entry in plays]
    ids += [str(track_id) for track_id in (queued or [])]
    vectors = []
    for track_id in ids[-CONTEXT:]:
        if track_id and track_id in embeddings:
            vectors.append(embeddings.vectors[embeddings.rows[track_id]])
    return vectors


def top_candidates(scores: np.ndarray, station: config.Station, *,
                   keys=None, budget=None) -> np.ndarray:
    """The pool the final sample draws from: one best, or the (capped) top k.

    With a ``capped`` budget, an over-budget genre or era may hold only
    ``variety_cap × k`` seats. Everything is still scored; the ranker keeps the
    best of every key, the dominant one just has fewer places in the pool.
    """
    if len(scores) == 1:
        return np.array([0])
    if station.pick_mode == "argmax" or not budget or keys is None:
        if station.pick_mode == "argmax":
            return np.array([int(np.argmax(scores))])
        k = min(max(1, station.pick_k), len(scores))
        top = np.argpartition(-scores, k - 1)[:k]
        return top[np.argsort(-scores[top])]

    k = min(max(1, station.pick_k), len(scores))
    order = np.argsort(-scores)
    seat = max(1, int(round(station.variety_cap * k)))
    counts: dict[tuple[str, str], int] = {}
    chosen: list[int] = []
    for raw in order:
        idx = int(raw)
        genre, era = keys[idx]
        genre_key = ("genre", genre) if genre and genre in budget.genres else None
        if genre_key is not None and counts.get(genre_key, 0) >= seat:
            continue
        era_key = ("era", str(era)) if era is not None and era in budget.eras else None
        if era_key is not None and counts.get(era_key, 0) >= seat:
            continue
        chosen.append(idx)
        if genre_key is not None:
            counts[genre_key] = counts.get(genre_key, 0) + 1
        if era_key is not None:
            counts[era_key] = counts.get(era_key, 0) + 1
        if len(chosen) >= k:
            break
    if len(chosen) < k:
        # The station has too few candidates outside the over-budget keys: fill
        # the remaining seats in score order rather than going empty.
        taken = set(chosen)
        for raw in order:
            idx = int(raw)
            if idx not in taken:
                chosen.append(idx)
                taken.add(idx)
                if len(chosen) >= k:
                    break
    return np.array(chosen)


def choose(scores: np.ndarray, station: config.Station, rng: random.Random, *,
           keys=None, budget=None) -> int:
    """Argmax, or a softmax draw from the (possibly capped) top k."""
    top = top_candidates(scores, station, keys=keys, budget=budget)
    if len(top) == 1:
        return int(top[0])
    logits = scores[top].astype(np.float64)
    logits -= logits.max()
    weights = np.exp(logits / max(float(station.pick_temperature), 0.05))
    weights /= weights.sum()
    return int(top[rng.choices(range(len(top)), weights=weights.tolist())[0]])


def pick_next(lib, station: config.Station, *,
              rng: random.Random | None = None,
              history=None, queued=None) -> Pick | None:
    """One track for the station, or None when the library has nothing playable.

    ``history`` and ``queued`` override the live ledger for a simulation; normal
    calls leave them None and read the station's own state.
    """
    rng = rng or random.Random()
    queued = memory.live_queued(station) if queued is None else list(queued)
    span = max(memory.TRACK_WINDOW, memory.ARTIST_WINDOW, CONTEXT,
               station.variety_window)
    plays = list(history) if history is not None else queue.recent(station, span)
    rows = candidates(lib, station, history=plays, queued=queued)
    if not rows:
        return None

    budget = variety.Budget()
    keys = None
    if station.variety_mode != "off":
        buckets = lib.caches.era_buckets(station)
        recent_ids = [str(entry.get("id") or "") for entry in plays]
        recent_ids += [str(track_id) for track_id in queued]
        recent = variety.recent_keys(
            lib, recent_ids[-max(station.variety_window, 1):], buckets)
        budget = variety.budgets(recent, station)
        keys = variety.keys_for_rows(rows, buckets)
        if station.variety_mode == "pause" and budget:
            kept = [(row, key) for row, key in zip(rows, keys)
                    if not budget.over(key)]
            if kept:
                rows = [row for row, _ in kept]
                keys = [key for _, key in kept]
            else:
                # The station is one genre or one era; enforcing would empty it.
                budget = variety.Budget()
                keys = variety.keys_for_rows(rows, buckets)

    embeddings = lib.caches.embeddings()
    ranker = lib.caches.ranker()
    context = _context(lib, station, embeddings, history=plays, queued=queued)

    analysed = []
    if embeddings is not None:
        analysed = [row for row in rows if row["id"] in embeddings]
    coverage = len(analysed) / len(rows) if rows else 0.0
    variety_labels = budget.labels() if budget else ()

    if (ranker is None or not context or not analysed
            or coverage < config.ANALYSIS_COVERAGE_FLOOR):
        row = rng.choice(rows)
        if not context:
            strategy, reason = "random", "random — no aired context yet"
        elif not analysed:
            strategy, reason = "random", "random — analysis incomplete"
        else:
            strategy, reason = "random-partial", "random — analysis incomplete"
        return Pick(track=lib.full(row), reason=reason, strategy=strategy,
                    coverage=round(coverage, 3), candidates=len(rows),
                    variety=variety_labels)

    matrix = embeddings.vectors[[embeddings.rows[row["id"]] for row in analysed]]
    scores = ranker.score(np.stack(context), matrix, chunk=config.RANKER_CHUNK)
    if not np.all(np.isfinite(scores)):
        row = rng.choice(analysed)
        return Pick(track=lib.full(row), reason="random — the ranker returned no score",
                    strategy="random", coverage=round(coverage, 3),
                    candidates=len(rows), variety=variety_labels)

    keys_by_id = ({row["id"]: key for row, key in zip(rows, keys)}
                  if keys is not None else None)
    candidate_keys = ([keys_by_id[row["id"]] for row in analysed]
                      if keys_by_id is not None else None)
    ceiling = float(np.max(scores))
    index = choose(scores, station, rng, keys=candidate_keys, budget=budget)
    row = analysed[index]
    return Pick(track=lib.full(row), reason="the ranker",
                strategy=station.pick_mode, coverage=round(coverage, 3),
                score=round(float(scores[index]), 3), ceiling=round(ceiling, 3),
                candidates=len(rows), variety=variety_labels)


def pick_and_air(station: config.Station, *, displace: bool = False,
                 log=print):
    """Pick one track and hand it to the mixer through the one commit point."""
    pick = pick_next(store.library(), station)
    if pick is None:
        log(f"picker: {station.id} has nothing playable")
        return None
    return air.air_pick(station, pick, displace=displace, log=log)


def detail(pick: Pick | None) -> dict:
    return pick.detail() if pick else {}


__all__ = ["candidates", "choose", "pick_and_air", "pick_next",
           "top_candidates"]

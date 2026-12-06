"""The pick: score the station's live candidate set and choose one track.

    E  the station's rules (the matcher), cached against the index
    X  on-air + queued + the last 40 plays + the last 12 artists + the last album
    C  E minus X, recomputed at every pick

The context is the last six tracks the picker chose, oldest first — plus the track on
air now when the fallback rotation is playing it, because that is what the next pick
has to follow. The ranker scores every
candidate embedding in chunks and the choice is either the argmax or a sample from
the top k. Before sampling, the top k is thinned to one track per artist and album
so a single record cannot fill the pool, then topped back up from the best
remaining scores. When the context is empty or too little of C has an embedding,
the station draws uniformly from C: without analysis Spica is random with repeat
guards, not "less good".

The windows relax in a fixed order when C is empty — track window, artist window,
album adjacency, then the whole station — but the on-air and queued exclusions
never relax.
"""

from __future__ import annotations

import random

import numpy as np

from .. import air, config, navidrome, queue, store
from .. import tags as tag_store
from ..queries import tracks as track_queries
from . import memory, penalties
from .schemas import Pick

CONTEXT = 6
TRANSITION_WEIGHT = 8.0
TRANSITION_DEADBAND = 0.15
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


def _is_pick(entry) -> bool:
    """Whether a ledger line came from the picker.

    `dj` is the source `plays` gives a track that is in the pick log; a missing
    source is a simulation's synthetic history, where every entry is a pick.
    """
    return str(entry.get("source") or "") in ("", "dj")


def _context(lib, station, embeddings, history=None, queued=None):
    """The last six picker picks (and what is on air now), oldest first.

    The pool rotation is not the model's context: a station that ran unheard for an
    hour should not have the next pick scored against an hour of tracks the picker
    never chose. The one exception is the track playing right now when it came from
    the rotation — it is what the next pick has to follow, so it stays at the end.
    Including the queued picks is what keeps planning ahead autoregressive: with
    KEEP_AHEAD=1 there is nothing queued at pick time, but a deeper queue would
    otherwise be scored against a context that ignored the picks already made.
    """
    if embeddings is None:
        return []
    plays = (queue.recent(station, memory.TRACK_WINDOW)
             if history is None else list(history))
    picked = [entry for entry in plays if _is_pick(entry)]
    if plays and not _is_pick(plays[-1]):
        picked.append(plays[-1])
    ids = [str(entry.get("id") or "") for entry in picked]
    ids += [str(track_id) for track_id in (queued or [])]
    vectors = []
    for track_id in ids[-CONTEXT:]:
        if track_id and track_id in embeddings:
            vectors.append(embeddings.vectors[embeddings.rows[track_id]])
    return vectors


def _diverse(scores: np.ndarray, rows, k: int) -> np.ndarray:
    """The best k, keeping one track per artist and album first.

    The encoder is context-free, so a whole record can occupy the head of the
    ranking. Reserving the first seat of each artist and album keeps the sample
    from being that one record; when the station has fewer distinct players than
    seats, the rest is filled from the best remaining scores, so the pool is
    always as wide as k.
    """
    chosen: list[int] = []
    rest: list[int] = []
    artists: set[str] = set()
    albums: set[str] = set()
    for i in np.argsort(-scores, kind="stable"):
        index = int(i)
        row = rows[index]
        artist = navidrome.name_key(row["album_artist"] or row["artist"] or "")
        album = row["album_id"] or ""
        if (artist and artist in artists) or (album and album in albums):
            rest.append(index)
            continue
        if artist:
            artists.add(artist)
        if album:
            albums.add(album)
        chosen.append(index)
        if len(chosen) >= k:
            return np.array(chosen)
    chosen.extend(rest[:k - len(chosen)])
    return np.array(sorted(chosen, key=lambda i: -float(scores[i])))


def top_candidates(scores: np.ndarray, station: config.Station,
                   rows=None) -> np.ndarray:
    """The best candidate, or the top k by score.

    Pass the candidate rows to thin the top k to one track per artist and album.
    """
    if len(scores) == 1:
        return np.array([0])
    if station.pick_mode == "argmax":
        return np.array([int(np.argmax(scores))])
    k = min(max(1, station.pick_k), len(scores))
    if rows is None:
        top = np.argpartition(-scores, k - 1)[:k]
        return top[np.argsort(-scores[top])]
    return _diverse(scores, rows, k)


def choose(scores: np.ndarray, station: config.Station, rng: random.Random,
           rows=None) -> int:
    """Argmax, or a softmax draw from the top k."""
    return _draw(scores, top_candidates(scores, station, rows=rows), station, rng)


def _draw(scores: np.ndarray, top: np.ndarray, station: config.Station,
          rng: random.Random) -> int:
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
    span = max(memory.TRACK_WINDOW, memory.ARTIST_WINDOW, CONTEXT)
    plays = list(history) if history is not None else queue.recent(station, span)
    rows = candidates(lib, station, history=plays, queued=queued)
    if not rows:
        return None

    axes = penalties.enabled(station)
    tag_map = (lib.caches.tags()
               if station.exclude_instrumental or station.penalize_transition
               else {})
    if station.exclude_instrumental and tag_map:
        kept = [row for row in rows
                if not tag_store.instrumental(tag_map.get(row["id"]))]
        if kept:
            rows = kept

    labels = axes + (("transition",) if station.penalize_transition else ())

    embeddings = lib.caches.embeddings()
    ranker = lib.caches.ranker()
    context = _context(lib, station, embeddings, history=plays, queued=queued)

    analysed = []
    if embeddings is not None:
        analysed = [row for row in rows if row["id"] in embeddings]
    coverage = len(analysed) / len(rows) if rows else 0.0

    if (ranker is None or not context or not analysed
            or coverage < config.ANALYSIS_COVERAGE_FLOOR):
        row = rng.choice(rows)
        if not context:
            strategy, reason = "random", "Random"
        elif not analysed:
            strategy, reason = "random", "Random"
        else:
            strategy, reason = "random-partial", "Random"
        return Pick(track=lib.full(row), reason=reason, strategy=strategy,
                    coverage=round(coverage, 3), candidates=len(rows),
                    penalties=labels)

    matrix = embeddings.vectors[[embeddings.rows[row["id"]] for row in analysed]]
    raw = ranker.score(np.stack(context), matrix, chunk=config.RANKER_CHUNK)
    if not np.all(np.isfinite(raw)):
        row = rng.choice(analysed)
        return Pick(track=lib.full(row), reason="Random",
                    strategy="random", coverage=round(coverage, 3),
                    candidates=len(rows), penalties=labels)

    ceiling = float(np.max(raw))
    scores = raw
    recent_ids = [str(entry.get("id") or "") for entry in plays]
    recent_ids += [str(track_id) for track_id in queued]
    if axes:
        buckets = lib.caches.era_buckets(station)
        counts = penalties.recent_counts(
            lib, recent_ids[-penalties.REPEAT_WINDOW:], buckets)
        scores = scores - penalties.penalty_for_rows(analysed, counts, buckets, axes)
    if station.penalize_transition and tag_map:
        recent = None
        for track_id in reversed(recent_ids):
            if track_id in tag_map:
                recent = tag_map[track_id]
                break
        if recent is not None:
            energy = tag_store.TARGET["energy"]
            valence = tag_store.TARGET["valence"]
            for i, candidate in enumerate(analysed):
                tags = tag_map.get(candidate["id"])
                if tags is None:
                    continue
                jump = max(abs(float(tags[energy]) - float(recent[energy])),
                           abs(float(tags[valence]) - float(recent[valence])))
                scores[i] -= TRANSITION_WEIGHT * max(0.0, jump - TRANSITION_DEADBAND)

    pool = top_candidates(scores, station, rows=analysed)
    index = _draw(scores, pool, station, rng)
    row = analysed[index]

    limit = 8 if station.pick_mode == "argmax" else min(max(1, station.pick_k), 64)
    shown = _diverse(scores, analysed, min(limit, len(scores)))
    top = [{
        "id": analysed[i]["id"],
        "artist": analysed[i]["artist"] or "",
        "title": analysed[i]["title"] or "",
        "score": round(float(scores[i]), 3),
    } for i in shown]
    if all(entry["id"] != row["id"] for entry in top):
        # A pool wider than the log window can still draw the long shot; show it.
        entry = {"id": row["id"], "artist": row["artist"] or "",
                 "title": row["title"] or "",
                 "score": round(float(scores[index]), 3)}
        top[-1:] = [entry]
    return Pick(track=lib.full(row), reason="Ranker",
                strategy=station.pick_mode, coverage=round(coverage, 3),
                score=round(float(raw[index]), 3), ceiling=round(ceiling, 3),
                candidates=len(rows), penalties=labels, top=tuple(top))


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

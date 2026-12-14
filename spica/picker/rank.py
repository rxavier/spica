"""The pick: score the station's live candidate set and choose one track.

E is the station's rules, X the live guards and C = E - X. The ranker scores every
candidate embedding against the picks back to the most recent rotation, always
including the track on air (even when the rotation is playing it), and the choice is
argmax or a sample from the top k, thinned to one track per artist and album. Each
artist's seat is sampled from its best few available tracks, so the pool varies the
song without giving one artist more seats. Without a context, or with too little of C
embedded, the station draws uniformly from C.

A candidate in the station's shortest duration tail pays a logit penalty when the
track on air is in that same tail, so two fragments do not chain.
"""

from __future__ import annotations

import random

import numpy as np

from .. import config
from .. import tags as tag_store
from ..queries import tracks as track_queries
from . import memory, penalties, year_escape
from .schemas import Pick

# The checkpoint takes up to six tracks. A truncation ablation on the test split
# (rows with >=2 history tracks, identical candidates) saturates by three to four:
# R@1 .0869 at one, .1025 at two, .1053 at three, .1066 at four, .1070 at six.
# Four is the knee: the track on air and the three picks that shape it.
CONTEXT = 4


def _ladder(shape):
    """Guard relaxation when the full set leaves nothing playable.

    Drop the pick-history track window, then the artist window, then album
    adjacency. The current track and everything queued stay blocked in every rung.
    The windows come from the station's own shape, not a fixed count.
    """
    return (
        (shape.track_window, shape.artist_window, True),
        (0, shape.artist_window, True),
        (0, 0, True),
        (0, 0, False),
    )


def candidates(lib, station, *, log=None, recent=None, history=None,
               queued=None, shape=None):
    """E minus X, relaxing the windows only when they leave nothing."""
    if shape is None:
        shape = lib.caches.station_shape(station)
    if recent is None:
        recent = memory.read_recent(
            station, history=history, queued=queued,
            need=max(shape.track_window, shape.artist_window))
    rows = lib.station_rows(station)
    if not rows:
        # A station whose rules match nothing is on air with the whole library,
        # rather than silent. navidrome.station_match already falls back locally;
        # this covers a genuinely empty index edit.
        rows = track_queries.playable_tracks(lib.conn)
        if log:
            log(f"picker: {station.id} matched nothing; using the whole library")
    for track_picks, artist_picks, albums in _ladder(shape):
        blocked = memory.guards(lib, station, track_picks=track_picks,
                                artist_picks=artist_picks, albums=albums,
                                recent=recent)
        out = [row for row in rows if blocked.allows(row)]
        if out:
            return out
    return list(rows)


def _context(lib, station, embeddings, history=None, queued=None, recent=None):
    """The context vectors, oldest first.

    Only picks are fed to the model. The track on air is always included (it may be
    a rotation someone just joined mid-song), then the picks before it, stopping at
    the most recent rotation: a rotation run is a gap, not a random sequence to score
    against. Queued picks are not context yet — they have not aired.
    """
    if embeddings is None:
        return []
    if recent is None:
        recent = memory.read_recent(station, history=history, queued=queued)
    plays = list(recent.plays)
    if not plays:
        return []
    ids = [str(plays[-1].get("id") or "")]
    for entry in reversed(plays[:-1]):
        if not memory.is_pick(entry):
            break
        ids.append(str(entry.get("id") or ""))
        if len(ids) >= CONTEXT:
            break
    ids.reverse()
    vectors = []
    for track_id in ids:
        if track_id and track_id in embeddings:
            vectors.append(embeddings.vectors[embeddings.rows[track_id]])
    return vectors


# The within-artist draw. Static for every station: the seat for an artist is
# sampled from its best few available tracks instead of taking the argmax, so a
# catalogue does not collapse onto one song when the hard track window releases
# it. Both constants are deliberately not station settings. SEAT_TEMPERATURE is
# measured in the ranker's own logits, so 1.0 is the raw scale; the station's
# pick_temperature shapes the draw across seats, never inside an artist.
SEAT_CANDIDATES = 4
SEAT_TEMPERATURE = 1.0


def _seat_draw(scores: np.ndarray, indices: list[int],
               rng: random.Random) -> int:
    """One track for an artist's seat, softmax over its best few scores."""
    if len(indices) == 1:
        return indices[0]
    logits = np.asarray(scores[indices], dtype=np.float64) / SEAT_TEMPERATURE
    logits -= logits.max()
    weights = np.exp(logits)
    weights /= weights.sum()
    return int(rng.choices(indices, weights=weights.tolist())[0])


def _diverse_exact(scores: np.ndarray, rows, k: int,
                   artists: list[str] | None = None) -> np.ndarray:
    """The best k, keeping one track per artist and album (deterministic)."""
    if artists is None:
        artists = [penalties.effective_artist(row) for row in rows]
    chosen: list[int] = []
    rest: list[int] = []
    seen_artists: set[str] = set()
    albums: set[str] = set()
    for i in np.argsort(-scores, kind="stable"):
        index = int(i)
        row = rows[index]
        artist = artists[index]
        album = row["album_id"] or ""
        if (artist and artist in seen_artists) or (album and album in albums):
            rest.append(index)
            continue
        if artist:
            seen_artists.add(artist)
        if album:
            albums.add(album)
        chosen.append(index)
        if len(chosen) >= k:
            return np.array(chosen)
    chosen.extend(rest[:k - len(chosen)])
    return np.array(sorted(chosen, key=lambda i: -float(scores[i])))


def _diverse(scores: np.ndarray, rows, k: int,
             rng: random.Random | None = None,
             artists: list[str] | None = None) -> np.ndarray:
    """The best k, keeping one track per artist and album first.

    The encoder is context-free, so a whole record can occupy the head of the
    ranking. Reserving the first seat of each artist and album keeps the sample
    from being that one record. Each artist's seat is drawn from its best
    ``SEAT_CANDIDATES`` available tracks (softmax at ``SEAT_TEMPERATURE``) when an
    RNG is given, so the same catalogue does not always offer the same song. The
    drawn track's own score places the seat in the pool, so a weak draw can move
    the artist down or out; the draw changes the song, never the seat count.

    Without an RNG the pool is the deterministic argmax per artist and album:
    direct callers and the ``argmax`` display path keep the old behaviour. When
    the station has fewer distinct players than seats, the rest is filled from the
    best remaining scores, so the pool is always as wide as k.

    ``artists`` is the per-row artist key when the caller has already computed it;
    the picker passes one list to both this function and ``_artist_rank``.
    """
    if artists is None:
        artists = [penalties.effective_artist(row) for row in rows]
    if rng is None:
        return _diverse_exact(scores, rows, k, artists=artists)
    groups: dict[str, list[int]] = {}
    for i in np.argsort(-scores, kind="stable"):
        index = int(i)
        artist = artists[index]
        # Rows without an artist identity each keep their own seat, as before.
        groups.setdefault(artist or f"\x00{index}", []).append(index)

    seats = [_seat_draw(scores, indices[:SEAT_CANDIDATES], rng)
             for indices in groups.values()]
    seats.sort(key=lambda i: -float(scores[i]))

    chosen: list[int] = []
    albums: set[str] = set()
    for index in seats:
        album = rows[index]["album_id"] or ""
        # A shared album already claimed by an earlier seat loses this seat, as in
        # the exact path; the artist is not reseated on another album.
        if album and album in albums:
            continue
        if album:
            albums.add(album)
        chosen.append(index)
        if len(chosen) >= k:
            return np.array(chosen)
    taken = set(chosen)
    for i in np.argsort(-scores, kind="stable"):
        index = int(i)
        if index in taken:
            continue
        chosen.append(index)
        taken.add(index)
        if len(chosen) >= k:
            break
    return np.array(sorted(chosen, key=lambda i: -float(scores[i])))


def top_candidates(scores: np.ndarray, station: config.Station,
                   rows=None, rng: random.Random | None = None,
                   artists: list[str] | None = None) -> np.ndarray:
    """The best candidate, or the top k by score.

    Pass the candidate rows to thin the top k to one track per artist and album.
    ``rng`` gives each artist's seat a sampled track; without it the seat is the
    deterministic argmax, which is also what ``argmax`` mode always uses.
    ``artists`` carries the per-row artist key when the caller has it already.
    """
    if len(scores) == 1:
        return np.array([0])
    if station.pick_mode == "argmax":
        return np.array([int(np.argmax(scores))])
    k = min(max(1, station.pick_k), len(scores))
    if rows is None:
        top = np.argpartition(-scores, k - 1)[:k]
        return top[np.argsort(-scores[top])]
    return _diverse(scores, rows, k, rng=rng, artists=artists)


def _draw(scores: np.ndarray, top: np.ndarray, station: config.Station,
          rng: random.Random) -> int:
    if len(top) == 1:
        return int(top[0])
    logits = scores[top].astype(np.float64)
    logits -= logits.max()
    weights = np.exp(logits / max(float(station.pick_temperature), 0.05))
    weights /= weights.sum()
    return int(top[rng.choices(range(len(top)), weights=weights.tolist())[0]])


def _artist_rank(scores: np.ndarray, rows, index: int,
                 artists: list[str] | None = None) -> int | None:
    """The chosen track's ordinal place in its artist's own score ranking.

    1 is the artist's top-scoring song. Ties break by candidate order, matching
    the stable sort the seat draw uses, so two equal scores do not both report 1.
    ``artists`` is the per-row artist key when the caller has it already.
    """
    if artists is None:
        artists = [penalties.effective_artist(row) for row in rows]
    artist = artists[index]
    if not artist:
        return None
    mine = float(scores[index])
    higher = 0
    ties_before = 0
    for j, key in enumerate(artists):
        if key != artist:
            continue
        value = float(scores[j])
        if value > mine:
            higher += 1
        elif value == mine and j < index:
            ties_before += 1
    return 1 + higher + ties_before


def pick_next(lib, station: config.Station, *,
              rng: random.Random | None = None,
              history=None, queued=None, escape: bool | None = None,
              chain: bool = True) -> Pick | None:
    """One track for the station, or None when the library has nothing playable.

    ``history`` and ``queued`` override the live ledger for a simulation; normal
    calls leave them None and read the station's own state. ``escape`` defaults to
    on for live calls and off for simulations; pass True to exercise the year
    guard against a synthetic history. ``chain`` turns the soft chain rule off for
    an A/B simulation.
    """
    rng = rng or random.Random()
    station_shape = lib.caches.station_shape(station)
    recent = memory.read_recent(
        station, history=history, queued=queued,
        need=max(station_shape.track_window, station_shape.artist_window,
                 station_shape.track_repeat_window))
    rows = candidates(lib, station, recent=recent, shape=station_shape)
    if not rows:
        return None

    axes = penalties.enabled(station)
    tag_map = (lib.caches.tags()
               if station.exclude_instrumental or station.penalize_transition
               else {})
    bpm_map = lib.caches.bpm() if station.penalize_transition else {}
    transition_scale = (lib.caches.transition_scale(station)
                        if station.penalize_transition else None)
    if station.exclude_instrumental and tag_map:
        kept = [row for row in rows
                if not tag_store.instrumental(tag_map.get(row["id"]))]
        if kept:
            rows = kept

    escape_fired = False
    if (escape is None and history is None) or escape:
        rows = year_escape.apply(lib, station, rows, recent)
        escape_fired = year_escape.fired(station.id)

    labels = axes + (("transition",) if station.penalize_transition else ())

    embeddings = lib.caches.embeddings()
    ranker = lib.caches.ranker()
    context = _context(lib, station, embeddings, recent=recent)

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
                    coverage=round(coverage, 3),
                    year=penalties.effective_year(row), year_escape=escape_fired,
                    candidates=len(rows), penalties=labels)

    matrix = embeddings.vectors[[embeddings.rows[row["id"]] for row in analysed]]
    raw = ranker.score(np.stack(context), matrix, chunk=config.RANKER_CHUNK)
    if not np.all(np.isfinite(raw)):
        row = rng.choice(analysed)
        return Pick(track=lib.full(row), reason="Random",
                    strategy="random", coverage=round(coverage, 3),
                    year=penalties.effective_year(row), year_escape=escape_fired,
                    candidates=len(rows), penalties=labels)

    ceiling = float(np.max(raw))
    scores = raw.copy()
    pick_ids = [str(entry.get("id") or "") for entry in recent.picks]
    counts = None
    buckets = None
    if axes:
        buckets = lib.caches.era_buckets(station)
        counts = penalties.recent_counts(
            lib, pick_ids[-station_shape.repeat_window:], buckets,
            half_life=station_shape.half_life)
        scores = scores - penalties.penalty_for_rows(
            analysed, counts, buckets, axes, window=station_shape.repeat_window)
    # The track axis is always on and looks past the hard track ban, so the song
    # that just left the guard still pays a soft cost.
    track_seen = penalties.track_counts(
        pick_ids[-station_shape.track_repeat_window:],
        station_shape.track_half_life)
    scores -= penalties.track_penalty_for_rows(
        analysed, track_seen, window=station_shape.track_repeat_window)
    current_ids = []
    if station.penalize_transition and (tag_map or bpm_map):
        # The jump is measured from what is on air, not from the last pick: someone
        # may have joined mid-song and the rotation may be what they hear.
        current_ids = ([str(recent.plays[-1].get("id") or "")]
                       if recent.plays else [])
        scores -= penalties.transition_penalty(
            analysed, tag_map, bpm_map, transition_scale, current_ids)

    # "Short" is the station's own bottom decile, so a 140s interlude after another
    # one is a chain on a long-form station while normal short-form pacing stays
    # untouched.
    chain_scores = None
    chain_active = False
    if chain and recent.plays:
        last_id = str(recent.plays[-1].get("id") or "")
        cdf = lib.caches.duration_cdf(station)
        last_duration = lib.duration_of(last_id)
        chain_active = cdf.shortness(last_duration) > 0.0
        if chain_active:
            chain_scores = penalties.chain_penalty(analysed, cdf, last_duration)
            scores -= chain_scores

    # One artist-key pass serves both the seat groups and the rank report.
    artist_keys = [penalties.effective_artist(row) for row in analysed]
    pool = top_candidates(scores, station, rows=analysed, rng=rng,
                          artists=artist_keys)
    index = _draw(scores, pool, station, rng)
    row = analysed[index]
    if chain_active:
        labels = labels + ("fragment chain",)

    # Where the chosen track sat inside its artist's own ranking. 1 is the
    # artist's argmax; larger means the within-artist draw moved the pick.
    artist_rank = _artist_rank(scores, analysed, index, artists=artist_keys)

    penalty_detail: dict[str, float] = {}
    if counts is not None and buckets is not None:
        if "genre" in axes:
            genre = str(row["genre"] or "")
            penalty_detail["genre"] = round(
                penalties.axis_penalty("genre", counts["genre"].get(genre, 0),
                                       station_shape.repeat_window)
                if genre else 0.0, 3)
        if "year" in axes:
            era = buckets.of(penalties.effective_year(row))
            penalty_detail["year"] = round(
                penalties.axis_penalty("year", counts["year"].get(era, 0),
                                       station_shape.repeat_window)
                if era is not None else 0.0, 3)
        if "artist" in axes:
            artist = penalties.effective_artist(row)
            penalty_detail["artist"] = round(
                penalties.axis_penalty("artist", counts["artist"].get(artist, 0),
                                       station_shape.repeat_window)
                if artist else 0.0, 3)
    if station.penalize_transition and (tag_map or bpm_map):
        penalty_detail["transition"] = round(
            float(penalties.transition_penalty(
                [row], tag_map, bpm_map, transition_scale, current_ids)[0]), 3)
    if chain_active:
        penalty_detail["fragment chain"] = round(float(chain_scores[index]), 3)
    track_cost = penalties.axis_penalty(
        "track", track_seen.get(str(row["id"] or ""), 0.0),
        station_shape.track_repeat_window)
    if track_cost:
        penalty_detail["track"] = round(track_cost, 3)

    if station.pick_mode == "argmax":
        shown = _diverse(scores, analysed, min(8, len(scores)),
                         artists=artist_keys)
    else:
        shown = [int(i) for i in pool[:64]]
    top = [{
        "id": analysed[i]["id"],
        "artist": analysed[i]["artist"] or "",
        "title": analysed[i]["title"] or "",
        "year": penalties.effective_year(analysed[i]),
        "raw": round(float(raw[i]), 3),
        "score": round(float(scores[i]), 3),
    } for i in shown]
    if all(entry["id"] != row["id"] for entry in top):
        # A pool wider than the log window can still draw the long shot; show it.
        entry = {"id": row["id"], "artist": row["artist"] or "",
                 "title": row["title"] or "",
                 "year": penalties.effective_year(row),
                 "raw": round(float(raw[index]), 3),
                 "score": round(float(scores[index]), 3)}
        top[-1:] = [entry]
    return Pick(track=lib.full(row), reason="Ranker",
                strategy=station.pick_mode, coverage=round(coverage, 3),
                score=round(float(raw[index]), 3), post=round(float(scores[index]), 3),
                ceiling=round(ceiling, 3), year=penalties.effective_year(row),
                artist_rank=artist_rank,
                penalty_detail=penalty_detail, year_escape=escape_fired,
                candidates=len(rows), penalties=labels, top=tuple(top))


__all__ = ["candidates", "pick_next", "top_candidates"]

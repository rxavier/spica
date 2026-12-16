# Picker guards, penalties and raw model rankings

This document describes exactly how a station turns its eligible library into one
chosen track. It covers the hard guards that remove candidates, the hard filters
that remove candidates, the soft penalties subtracted from model logits, and how
all of them interact with the raw ranker output and the sampling step.

The implementation lives in `internal/rules`, `internal/picker` (`rank.go`,
`memory.go`, `penalties.go`, `shape.go`, `rankmath.go`) and `internal/config`.

## Station settings and defaults

A station is defined in `config/stations.json` and edited in the console. Its identity
and stream switches are covered in [Streams and station identity](streams.md); this
document covers the rules that choose tracks.

| field | default | what it does |
|---|---|---|
| `include_genres` / `exclude_genres` | empty | genre allow and deny lists; an empty include allows the whole library |
| `include_artists` / `exclude_artists` | empty | always-welcome and never-play artist lists |
| `year_from` / `year_to` | unset | inclusive release-year bounds; unknown year passes |
| `min_duration` / `max_duration` | unset | bounds in seconds; 0 or empty means no bound |
| `pick_mode` | `topk` | `topk` samples from the best k, `argmax` takes the single best |
| `pick_k` | `16` | size of the `topk` sample, clamped to 1–500 |
| `pick_temperature` | `0.5` | softmax temperature of the `topk` draw, clamped to 0.05–5 |
| `always_pick` | `true` | keep programming even when nobody is listening |
| `penalize_genre` / `penalize_year` / `penalize_artist` | off / on / on | soft recency-weighted repeat penalties |
| `min_popularity` / `max_popularity` | unset | relative percentile band inside each artist, 0–100 |
| `exclude_instrumental` | `false` | hard filter on tagger instrumentalness ≥ 0.8 |
| `penalize_transition` | `false` | soft penalty on abrupt tag and BPM jumps from the track on air |

## Order of operations

For one pick on a station:

1. **Station rules** produce the eligible track set `E`.
2. **Live guards** remove tracks that cannot air now, producing `E - X`. The guard
   ladder relaxes only its own windows if that would leave nothing.
3. **Instrumental filter** (optional) removes candidates whose tagger
   `instrumentalness >= 0.8`, unless that would empty the set.
4. **Year escape** (hard guard, live default on) may remove candidates inside the
   current era when the recent pick years are clustered.
5. If the station has no embeddings, no model context, an empty analysed subset,
   or embedding coverage below `0.5`, the picker draws **uniformly at random** from
   the surviving candidates instead of scoring them.
6. Otherwise the **ranker scores every analysed candidate** against the context,
   producing raw logits `raw[i]`.
7. **Soft penalties** are subtracted from `raw` to produce `scores`. They never
   remove a candidate.
8. **Diversity and sampling** turn `scores` into the chosen track: `argmax` or
   top-k seats with per-artist draws, then the station temperature draw.

The model's `raw` logits are never changed in place. The chosen pick records the
chosen track's `raw` logit, its post-penalty `score`, and `ceiling` (the maximum raw
logit before any soft penalty).

## Station shape

Most windows are derived from the station's own eligible rows (`internal/picker/shape.go`),
not fixed constants:

- `tracks`, `artists` (distinct normalised record artists), `albums` (distinct album
  ids), `years` (distinct positive effective years), `span = max year - min year`.
- `artist_window = clamp(round(sqrt(artists)), 12, 48)`
- `track_window = clamp(round(sqrt(tracks)), 48, 80)`
- `repeat_window = track_window`
- `half_life = max(4, round(repeat_window / 3.3))`
- `track_repeat_window = 2 * track_window`
- `track_half_life = max(4, round(track_repeat_window / 3.3))`
- `escape_short = clamp(round(span / 30), 1, 2)` (2 when span is 0)
- `escape_long = clamp(round(span / 10), 3, 6)` (6 when span is 0)
- `escape_radius = clamp(round(span / 6), 2, 10)` (10 when span is 0)
- `escape_cooldown = clamp(round(artist_window / 2), 4, 12)`

`round` is round-half-to-even. The artist key is
`name_key(album_artist or artist)`: NFKD, combining marks stripped, curly quotes
and typographic dashes normalised, case-folded, whitespace collapsed. The year
key is `mbz_year` when non-zero, otherwise the album `year`; `0` means unknown.
These windows are derived, not station settings: the station's eligible pool is the
input, so a large station gets a longer track and artist window and a narrow year range
gets a narrower escape.

## Station rules (hard eligibility)

Station rules live in `internal/rules` and are shared by the picker, the pool
builder, the console preview and the API. A track that fails them cannot play on
that station:

- Must have a non-empty URI.
- Duration: tracks shorter than the global 30 s floor (when duration is known) are
  excluded; station `min_duration`/`max_duration` apply when set to a positive
  number. Unknown duration (`0`) is never vetoed. A zero station bound means no
  bound.
- Year: `year_from`/`year_to` are inclusive bounds when non-zero; unknown year
  (`0`) passes.
- Artists: `exclude_artists` always wins, matching either the track artist or the
  record (album) artist, case-insensitively. Any match in `include_artists` is a
  way in.
- Genres: track labels are canonicalised and expanded through the operator alias
  rules; `include_genres` and `include_artists` are ORed (match any one). If either
  list is non-empty, the track must match at least one included genre or included
  artist. `exclude_genres` removes a match unless the track is also explicitly
  named in `include_artists`.
- Popularity (`min_popularity`/`max_popularity`): percentile within the artist's
  own ListenBrainz playcounts. Artists with too few figures, a low ceiling or
  mostly zero plays are ignored; unknown tracks pass. If the band would empty the
  station, the band is ignored rather than silencing it.
- If the station rules match **no** tracks at all, the picker logs a warning and
  falls back to the whole playable library.

### Popularity band

Off by default. `min_popularity` and `max_popularity` are percentiles inside the
artist's own ListenBrainz figures: 0 is their least played track, 100 their most. The
band is a station rule, so the fallback rotation obeys it too.

An artist is ignored by the band when fewer than five of their tracks have a figure,
their ceiling is under 100 plays, or half their tracks are at zero. A band that would
leave the station with nothing is ignored as well. A track with no figure at all (no
recording MBID, or no ListenBrainz match) is unknown and passes.

## Live guards (hard exclusions)

Guards are built from the play ledger and the live mixer queue
(`internal/picker/memory.go`). A ledger entry counts as a **pick** when its
`source` is `"dj"` or empty; fallback rotation airings are transport and do not
enter the pick windows. The newest play entry is the **current track**, whatever
its source; all queued track ids come from the mixer queue.

The full guard set blocks:

- **Track ids:** the last `track_window` picked tracks, the current track, and
  every queued track.
- **Artists:** the artists of the last `artist_window` picks before the current
  track, the current track's artist (or, if the track left the index, the artist
  name recorded in the ledger), and artists of all queued tracks.
- **Albums:** the current track's album and the first queued track's album.

Artist matching uses the normalised record artist key. An empty component is
ignored (a track with no album id or artist key is not blocked by that
component).

### Guard relaxation ladder

If the full guard set leaves no candidates, the picker relaxes in this order:

1. full: `track_window`, `artist_window`, albums on
2. `track_window=0` (keep artist window + album adjacency)
3. `artist_window=0` as well (keep album adjacency)
4. albums off too

The current track and all queued tracks remain blocked at every rung. If even the
last rung leaves nothing, the surviving set falls back to the station rows.

## Hard filters

### Instrumental filter (`exclude_instrumental`)

When enabled and tag rows exist for the installed tagger, candidates with
`instrumentalness >= 0.8` are removed before the model is scored, and from the
station's fallback rotation pool. If every candidate would be removed, the picker
filter is skipped for that pick (the original rows are kept) rather than starving the
station. Missing tags do not remove a track.

### Year escape

A process-local, per-station hard guard that prevents the ranker's year input
from trapping a station inside one era. It runs on live picks by default; the
simulator turns it on only with `--year-escape`.

It examines the newest 6 **pick** years (effective year; unknown = 0) and picks
the first matching suffix:

- `n = 3`: all 3 known and span `<= 0` (same year)
- `n = 4`: at least 4 known and span `<= shape.escape_short`
- `n = 6`: at least 4 known and span `<= shape.escape_long`

When a suffix triggers, the centre is the median of its known years. The allowed
outsider set is rows whose |year - centre| is strictly greater than a radius.
Radii tried from largest to smallest are `escape_radius`, capped/deduplicated
against `8, 6, 4, 2` (only values `<= escape_radius`). The escape keeps at least
`max(1, min(40, len(rows) // 3))` candidates: the first radius that leaves enough
is used. Unknown years are not outsiders while a known-year outsider fits; if no
radius clears the minimum, a last-resort pass at radius 2 admits unknown years. If
that still leaves fewer than the minimum, the normal rows are kept.

A fired escape holds the same centre for the next 2 picks (`until = pick + 2`),
then starts a cooldown of `escape_cooldown` picks before another escape can fire
(`last_escape` is set when it fires). State resets on process restart.

## Ranker scoring

The ranker is context-free per track and scores each candidate embedding against
a context of up to 4 embeddings (`pickNext` constant `CONTEXT = 4`):

- The context starts with the track on air (last play entry), then walks backward
  through the previous picks until it hits a non-pick (rotation run) or reaches 4.
  Only tracks with stored embeddings enter the context.
- If there is no context, no ranker, no analysed candidates, or embeddings cover
  less than `ANALYSIS_COVERAGE_FLOOR = 0.5` of the candidate set, the pick falls
  back to uniform random selection (no model scores, no soft penalties).
- The model scores only candidates with embeddings (`analysed`); candidates
  without an embedding cannot be chosen by the ranker path. Coverage is
  `len(analysed) / len(rows)`.
- Raw logits are used as-is: higher is better. If any raw logit is non-finite the
  pick falls back to uniform random over `analysed` tracks.

## Soft penalties

`pick_temperature` samples lower-ranked tracks from the same neighbourhood, while a
repeat penalty nudges the score away from whatever has been over-represented recently.
Soft penalties are subtracted from the raw logits (`scores[i] = raw[i] -
penalty[i]`) before top-k/argmax selection. They never remove candidates; they
only change their relative rank. All are capped at **8.0 logits**.

### Recency-weighted repeat counts

For a window of the newest picks (oldest first), picks are given weights:

```
age = len(ids) - 1 - index   # newest pick has age 0
raw = 0.5 ** (age / half_life)
weight = raw * len(ids) / sum(raw)
```

Weights are normalised back to the window length, so an evenly spread history
keeps the same total weight while recent airings dominate. A missing track row
still occupies a slot in the normalisation but contributes no key. Only pick
entries (`dj`/empty source) are counted.

### Repeat penalties: genre, year, artist

Three independent station toggles (`penalize_genre` default off,
`penalize_year` default on for new stations, `penalize_artist` default on):

- Window: last `repeat_window` picks, using `half_life`.
- Genre key: stored canonical first genre label of the track (`tracks.genre`).
- Year key: equal-population bucket of the station's effective years (up to 10
  buckets over the station's sorted known years; edges are the years at
  round(i*N/10)-1, deduplicated). Unknown years get no bucket and no penalty.
- Artist key: `name_key(album_artist or artist)`.
- Ramp:
  - genre and year: `8 / repeat_window` per weighted count
  - artist: `8 / 8 = 1` per weighted count (fixed, independent of window)
- Penalty for each enabled axis on a candidate:
  `min(8.0, ramp * weighted_count(key))`.
- The axes add together on one candidate.

The artist ramp stays linear because the hard artist guard already spaces
airings; the first repeat still costs `1.0`.

### Track repeat penalty (always on)

Not a station toggle. Window: the last `track_repeat_window` (`2 * track_window`)
picks, using `track_half_life`; key is the track id. Ramp is `8 / 4 = 2` per
weighted count, capped at 8. Because the hard track guard bans the last
`track_window` picks, normally at most one prior airing lies in the extra soft
window, giving roughly a 1.6-logit nudge when the song exits the hard ban.

### Transition penalty (`penalize_transition`, default off)

Compares each candidate with the **track on air** (last play entry, whether pick
or rotation), using the last entry in the play history that has a tag vector or
BPM:

- Axes and weights:
  - energy 0.4
  - valence 0.2
  - acousticness 0.15
  - danceability 0.15
  - BPM 0.1
- Each scalar axis (`energy`, `valence`, `acousticness`, `danceability`) computes
  `excess = max(0, |candidate - last| / scale - 0.75)`; `cost += weight * excess`.
- BPM computes `delta = |log2(candidate_bpm) - log2(last_bpm)|`, folds to the
  nearest octave with `delta = |delta - round(delta)|`, then uses the same
  `0.75` deadband and `excess`.
- Scale per axis is the station's own interquartile range (`p75 - p25`) over
  analysed rows, floored at `0.05`; if there are fewer than 8 samples the default
  is used: energy 0.30, valence 0.32, acousticness 0.34, danceability 0.20,
  BPM 0.42. A missing or zero scale drops that axis.
- Missing tags or BPM drop only that axis for that candidate. If neither the
  last track nor the candidate has usable values, the penalty is 0.
- Final penalty: `min(8.0, 8.0 * cost)`.

### Fragment chain penalty (soft, always on for live picks)

Not a station toggle. Uses the station's own duration distribution:

- `percentile(d) = (count_less + count_equal) / (2 * N)` with ties counted at
  their midpoint; unknown duration and empty distribution return percentile 1.
- `shortness(d) = max(0, (0.10 - percentile(d)) / 0.10)`, so 1 is the shortest
  bottom edge and 0 at/above the 10th percentile.
- Only applies when the track on air's shortness is `> 0`. Each candidate gets
  `penalty = 8.0 * last_shortness * candidate_shortness`, so a fragment after a
  fragment is pushed down while normal short tracks on a short-form station are
  not penalised. `chain=false` in the simulator disables it.

## Turning scores into the chosen track

All of this uses the **post-penalty** scores, while `raw` remains the model's
original logit for diagnostics.

- `pick_mode = "argmax"`: choose the single highest post-penalty score (ties keep
  earliest candidate order).
- `pick_mode = "topk"` (default), `pick_k` clamped to `[1, 500]` and the
  candidate count:
  1. Group analysed candidates by effective artist key in descending post-penalty
     score order (stable ties by candidate order).
  2. Each artist's seat is drawn from its best `4` available tracks
     (`SEAT_CANDIDATES = 4`) with softmax temperature `1.0` in raw logit units
     (`SEAT_TEMPERATURE = 1.0`), so one artist gets one seat but not always its
     argmax song.
  3. Sort seats by the chosen track's post-penalty score, descending.
  4. Take seats while enforcing one track per album; if an artist's seat collides
     on an already-used album it is skipped, not reseated.
  5. If fewer than `k` seats exist, fill from the best remaining candidates by
     post-penalty score until `k` is reached.
  6. Return the `k` chosen indices sorted by post-penalty score descending.
  7. Draw the final track from those `k` by softmax with
     `pick_temperature` (clamped `>= 0.05`): `exp((score - max) / temperature)`.

The station's `pick_temperature` shapes the draw across artists/seats; the
within-artist seat draw is always temperature 1.0. `argmax` ignores the seat draw
and takes the top post-penalty candidate. When all candidate scores are identical
the draw still uses the RNG.

## Logging and diagnostics

The picked track records:

- `raw`: raw ranker logit (pre-penalty)
- `score`/`post`: post-penalty score used for selection
- `ceiling`: highest raw logit before penalties across analysed candidates
- `penalty_detail`: each active axis's cost on the chosen track (rounded to 3
  decimals), including `track`, `genre`, `year`, `artist`, `transition` and
  `fragment chain` when active
- `year_escape`: whether the year escape fired on this pick
- `candidates`: count of surviving rows after rules/guards/filters/escape
- `coverage`: share of those rows that have embeddings
- `artist_rank`: the chosen track's 1-based ordinal among its own artist's
  candidates by post-penalty score
- `top`: the up-to-64 logged ranked candidates (or 8 for argmax), each with
  `id`, `artist`, `title`, `year`, `raw`, and `score`.

`spica audit` re-ranks recorded top lists under penalty variants, and
`spica simulate` replays the whole path with an in-memory history for `--steps`
picks (including `--mode argmax`, `--k`, `--temperature`, penalty toggles,
`--year-escape`, `--no-chain`, and the simulation-only `--min-p` sampler).

Before trusting a station, simulate it against the analysed store:

```sh
spica simulate --station example --steps 200
spica simulate --station example --steps 200 --mode argmax
spica simulate --station example --steps 200 --k 8 --temperature 0.5
spica simulate --station example --steps 200 --penalize-artist
spica simulate --station example --steps 200 --penalize-genre --penalize-year
spica simulate --station example --steps 200 --year-escape
```

The simulation replays the exact pick path with a history it appends to, and reports
artist and track gaps, label entropy against the station's own, and the embedding
cosine to the first pick over time. The hard year-escape guard runs on live picks;
`--year-escape` turns it on for the simulator too. It is the test for "does the station
circle back to the same sound?" — the artist guard prevents the same artist, not the
same style.

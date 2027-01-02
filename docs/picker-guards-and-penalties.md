# Picker guards, penalties and raw model rankings

This document describes exactly how a station turns its eligible library into one
chosen track. It covers the hard guards that remove candidates, the hard filters
that remove candidates, the soft penalties subtracted from model logits, and how
all of them interact with the raw ranker output and the sampling step.

The implementation lives in `internal/rules`, `internal/picker` (`rank.go`,
`memory.go`, `penalties.go`, `shape.go`, `rankmath.go`) and `internal/config`.

## Station rules and settings

A station's rules are stored in `config/stations.json` and edited in the console.

### Raw membership: genres, artists, albums and tracks

- `include_genres` / `exclude_genres` — genre labels. Any included genre matches;
  any excluded genre vetoes. Station genre selection and track labels both resolve
  through the canonical genre rollup (operator aliases then builtin spellings), so
  one selection catches all mapped raw labels. The station dropdown lists those
  canonical rollups with distinct track counts.
- `include_artists` / `exclude_artists` — artist or album-artist names (folded,
  case-insensitive).
- `include_albums` / `exclude_albums` — albums keyed by the server's album id (with a
  record-artist/title fallback for tracks without one).
- `include_tracks` / `exclude_tracks` — explicit per-track overrides.

Specificity decides conflicts: **track > album > artist > genre**. Within one
level, **exclude beats include**. A more specific rule beats a broader one in both
directions — for example an album include plays even when its artist is excluded,
and an album exclude vetoes even when its artist is included. If no include rule is
configured the raw membership is the whole playable library; if any include rule
exists and none matches, the track is not in the station.

Track overrides sit above everything: an included track plays and an excluded track
does not, ignoring the other rules and all post-hoc filters. Excludes win if an id
appears in both. A track include on its own does not turn a whole-library station
into a one-track station; it pins that track in. Artist, album and genre rules are
subject to post-hoc filters.

### Post-hoc filters

Applied to tracks that passed raw membership (and not to track overrides):

- `year_from` / `year_to` — inclusive year bounds.
- `min_duration` / `max_duration` — inclusive duration bounds in seconds.
- `min_popularity` / `max_popularity` — relative popularity band (0–100): a
  track's ListenBrainz play count as a percentage of its artist's most played
  recording when a ListenBrainz token is configured, or of the artist's total
  ListenBrainz listens otherwise. Artists without a stored popularity figure fall back
  to a percentile inside their owned tracks; artists with too few figures, a low
  ceiling or mostly zero plays have no profile.
- `tag_ranges` — inclusive min/max bounds for the reliable tagger outputs:
  valence, energy, danceability, instrumentalness, acousticness and loudness.

Unknown values pass every post-hoc filter: a track with no year, duration,
popularity profile or not-yet-analysed tag is left alone.

### Settings

| field | default | what it does |
|---|---|---|
| `pick_mode` | `topk` | `topk` samples from the best k, `argmax` takes the single best |
| `pick_k` | `16` | size of the `topk` sample, clamped to 1–500 |
| `pick_temperature` | `0.5` | softmax temperature of the `topk` draw, clamped to 0.05–5 |
| `always_pick` | `true` | keep programming even when nobody is listening |
| `penalize_artist` | `true` | soft recency-weighted artist repeat penalty |
| `prevent_style_anchoring` | `true` | ledger budget that discourages staying near the same style, with a forced style change when the budget runs out |
| `weight_artists_by_catalog` | `false` | give larger-catalog artists extra top-k seats and shorten their artist cooldown and soft penalty by the square root of their share |
| `penalize_transition` | `false` | soft penalty on abrupt tag and BPM jumps from the track on air |
| `cue_preset` | `standard` | transition cue policy: `off`, `gentle`, `standard` or `aggressive` |
| `cue_max_intro_trim` / `cue_max_outro_trim` | no cap | optional seconds cap on intro/outro trimming |
| `cue_max_overlap` | preset | optional override for the maximum crossfade overlap in seconds |

A track is playable when it has a non-empty URI and its known duration is at least
the global 30 s floor (`config.MinTrackS`). Unknown duration is allowed.

### The console table

Genres stay as wide rules in the station form. The library table can be viewed by
**Track**, **Artist** or **Album**:

- **Track view** shows every playable track with its included/excluded state, the
  winning reason (for example `album include: Artist — Album`, `artist exclude: X`,
  `year 2010 above 1999` or `track include override`) and lower-priority matches
  that were overridden. Row actions add or remove `include_tracks` /
  `exclude_tracks` overrides.
- **Artist view** aggregates tracks by record artist; **Album view** aggregates by
  album. Each row shows its explicit rule state (`included rule`, `excluded rule`
  or `no rule`) and how many matching tracks are included or excluded. Row actions
  add, switch or clear `include_artists` / `exclude_artists` or
  `include_albums` / `exclude_albums`, affecting existing and future tracks.
  The All / Included / Partial / Excluded toggle filters these views by effective
  track outcome: Included shows rows where every track is included, Excluded where
  every track is excluded, and Partial where some tracks are in and some are out.

Search, multi-select dropdowns for artist, album and track (OR within one dropdown,
AND across filters) and ranges for year, length, popularity and the six reliable
tags shape only the table; they never become station rules. **Include all** and
**Exclude all** add rules or overrides for every row in the current filtered view,
not just the visible page.

Rule edits, artist/album rules and track overrides live in the form until **Save and
rebuild rotation** commits them; saving refreshes the table and summary. Rules that
resolve to no playable tracks are refused rather than leaving a silent station.

## Order of operations

For one pick on a station:

1. **Station rules** produce the eligible track set `E`.
2. **Live guards** remove tracks that cannot air now, producing `E - X`. The guard
   ladder relaxes only its own windows if that would leave nothing.
3. **Year and style budgets** (guardrails, live default on) may filter candidates:
   when the year budget is exhausted, picks must move away from the recent years;
   when the style-anchoring budget is exhausted, picks must move away from the
   recent sound.
4. If the station has no embeddings, no model context, an empty analysed subset,
   or embedding coverage below `0.5`, the picker draws **uniformly at random** from
   the surviving candidates instead of scoring them.
5. Otherwise the **ranker scores every analysed candidate** against the context,
   producing raw logits `raw[i]`.
6. **Soft penalties** are subtracted from `raw` to produce `scores`. They never
   remove a candidate.
7. **Diversity and sampling** turn `scores` into the chosen track: `argmax` or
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

`round` is round-half-to-even. The artist key is
`name_key(album_artist or artist)`: NFKD, combining marks stripped, curly quotes
and typographic dashes normalised, case-folded, whitespace collapsed. The year
key is `mbz_year` when non-zero, otherwise the album `year`; `0` means unknown.
These windows are derived, not station settings: the station's eligible pool is the
input, so a large station gets a longer track and artist window. The year-budget
movement threshold is `clamp(round(span / 6), 2, 10)` (10 when span is 0).

The shape also records each artist's eligible track count. With
`weight_artists_by_catalog` on, an artist's relative share is
`w = artist_tracks * artists / tracks` (`1` means equal share), and it drives the
extra top-k seats and the relaxed artist guard/penalty below.

## Live guards (hard exclusions)

Guards are built from the play ledger and the live mixer queue
(`internal/picker/memory.go`). Picker picks and fallback rotations keep
**separate histories**: a picker entry counts as a pick when its `source` is
`"picker"` or empty, and a fallback-rotation entry counts as a rotation when its
`source` is `"fallback_rotation"`. Picker guard windows count picker picks plus
the ledger entry marked `boundary: true` (the track that was on air when a
listener joined live), even when that entry came from fallback rotation;
rotation guard windows count only rotation airings. The newest live play entry
is the **current track**, whatever its source, and all queued track ids come
from the mixer queue; those boundary guards block both modes.

The same play ledger carries the off-air synthetic clock. Those rows are marked
`offair: true` and keep their real `picker` or `fallback_rotation` source. Live
guards ignore off-air rows except a `boundary: true` row, which is the off-air
track that became live when a listener joined. Off-air guards read only off-air
rows, plus the current live track carried when a station goes off air, so live
and synthetic histories never seed each other's windows. History displays still
include both kinds of row.

The full guard set blocks:

- **Track ids:** the last `track_window` tracked airings of that mode, the current
  track, and every queued track.
- **Artists:** the artists of the last `artist_window` tracked airings before the
  current track, the current track's artist (or, if the track left the index, the
  artist name recorded in the ledger), and artists of all queued tracks. With
  `weight_artists_by_catalog` on, picker selection and fallback rotation use each
  artist's window `clamp(round(artist_window / sqrt(w)), 1, artist_window)`;
  below-average artists keep the full window. The rotation pool ordering uses the
  same per-artist cooldown.
- **Albums:** the current track's album and the first queued track's album.

Artist matching uses the normalised record artist key. An empty component is
ignored (a track with no album id or artist key is not blocked by that
component).

Fallback rotation selection reuses the same guard ladder and pool order: it scans
the rotation pool in order for the first track the rotation guards allow, then
relaxes the windows when nothing remains. Rotation tracks are queued by the picker
like any other pick; the mixer has no library source of its own, so a picker that
cannot supply a track leaves the station silent until it recovers.

### Guard relaxation ladder

If the full guard set leaves no candidates, picker and rotation selection relax in
this order:

1. full: `track_window`, `artist_window`, albums on
2. `track_window=0` (keep artist window + album adjacency)
3. `artist_window=0` as well (keep album adjacency)
4. albums off too

The current track and all queued tracks remain blocked at every rung. If even the
last rung leaves nothing, the surviving set falls back to all station rows (or the
head of the rotation pool for rotations).

## Year budget (always on)

The year budget replaces the old year-bucket repeat penalty and year escape with
one ledger-derived leaky budget:

- Recent pick years (effective year; unknown years are incomparable) are compared
  to the preceding `window = 8` picks by recency-weighted kernel proximity:
  `kernel(d) = max(0, 1 - d / movement)` where `d` is the year distance and
  `movement = clamp(round(span / 6), 2, 10)` (10 when span is 0). Each pick spends
  its weighted proximity to the prior years, decayed with `half_life = 8` picks.
- Capacity is `6.0` still-picks; pressure is `spent / capacity`, clamped to
  `[0, 1]`. A candidate's soft year penalty is
  `min(8, 8 * pressure * proximity)` and is added to the other soft penalties.
- At `pressure = 1` the guardrail filters candidates to years at least `movement`
  away from every reference year, relaxing through 0.75/0.5/0.25 of that threshold
  and then admitting unknown years, always preserving the usual minimum pool. A
  fired guardrail is recorded on the pick as `year_escape`; the 4-pick hold
  reference is reconstructed from those ledger flags, so restarting does not lose
  it.

Spending, pressure, reference years and hold state are all recomputed from the
ledger every pick; there is no process-local penalty state.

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

`pick_temperature` samples lower-ranked tracks from the same neighbourhood, while
soft penalties nudge the score away from what has been over-represented recently or
from an over-used era or style. Soft penalties are subtracted from the raw logits
(`scores[i] = raw[i] - penalty[i]`) before top-k/argmax selection. They never remove
candidates; only the budget guardrails at exhaustion filter candidates. All soft
penalties are capped at **8.0 logits**.

### Recency-weighted artist repeat penalty

For a window of the newest picks (oldest first), picks are given weights:

```
age = len(ids) - 1 - index   # newest pick has age 0
raw = 0.5 ** (age / half_life)
weight = raw * len(ids) / sum(raw)
```

Weights are normalised back to the window length, so an evenly spread history
keeps the same total weight while recent airings dominate. A missing track row
still occupies a slot in the normalisation but contributes no key. Only pick
entries (`picker`/empty source) are counted.

`penalize_artist` (default on) uses the last `repeat_window` picks with
`half_life`. The artist key is `name_key(album_artist or artist)`; the ramp is
`8 / 8 = 1` per weighted count (fixed, independent of window), and the candidate
penalty is `min(8.0, ramp * weighted_count(artist))`. With
`weight_artists_by_catalog` on, `weighted_count` is divided by `sqrt(w)` when
`w > 1`; below-average artists are unchanged. The ramp stays linear because the
hard artist guard already spaces airings; the first repeat still costs `1.0`.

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

### Prevent style anchoring (`prevent_style_anchoring`, default on)

This is the other side of smooth transitions. Smooth transitions push against
individual jarring jumps; prevent style anchoring pushes against staying too close
to the same sound for too long. Both use the same tag/BPM axes and station
`TransitionScale`, leaving a middle band where the station can move naturally.

- Movement between two tracks is the weighted average of axis deltas divided by
  their scales (BPM folds to the nearest octave), comparing only axes both tracks
  have; if less than 25% of the axis weight is shared the pair is incomparable.
- Recent pick IDs (ledger) are compared to the preceding `window = 8` picks by
  recency-weighted kernel proximity: `kernel(d) = max(0, 1 - d / movement)` with
  `movement = 0.8`. Each pick spends its weighted proximity to the prior picks; the
  spend decays with `half_life = 8` picks into a running spent total recomputed
  from the ledger every pick.
- Budget capacity is `6.0` still-picks; pressure is `spent / capacity`, clamped to
  `[0, 1]`. The first `grace = 0.7` of pressure is free, so normal movement stays
  unpenalised even though it spends some budget. Above grace the active pressure is
  `((pressure - grace) / (1 - grace)) ** power` with `power = 0.5`; the concave
  curve makes the penalty bite soon after grace rather than ramping slowly. Soft
  candidate penalty is `min(8, 8 * active pressure * proximity)`, added to the
  other soft penalties. It is reported as `style anchoring` in `penalty_detail`
  and listed in `penalties`.
- At `pressure = 1` the guardrail filters candidates to those at least `movement`
  away from every reference pick (relaxing through 0.75/0.5/0.25 of that threshold,
  then admitting tracks without comparable tags, always keeping the usual minimum
  candidate pool). The guardrail is recorded as `style_escape` on the pick; the old
  reference is held for 4 picks by reconstructing it from those ledger flags, so
  the hold and budget both survive restarts. The guardrail is a fallback; normally
  the growing soft penalty moves the station before the budget reaches zero.

The simulator exposes this with `--prevent-style-anchoring` and tuning overrides
`--style-budget`, `--style-movement`, `--style-half-life`, `--style-window`,
`--style-grace`, `--style-power`, `--year-budget`, `--year-movement`,
`--year-half-life` and `--year-window`.
Reports include consecutive/head/mid/tail tag and year movement, penalized pick
counts, mean/max penalties, and guardrail fire counts.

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

## Operator directives

The station **Queue** tab has admin-only pick controls while the station is on air
(a live mount with at least one listener); off-air requests are rejected with `422`.
Directives are persisted per station in `state/directives/<station>.json`, apply to
the next `ContextSize = 4` picker picks, and are cleared when the station has no
listeners, stops its encoder, or falls back to guarded rotation. A directive step is
consumed when the pick airs, so replacing a queued pick before it airs does not spend
a step. Their reference is the track on air when the admin pressed the button.

- **Skip now** cuts the current track and moves to the track already queued next.
  If nothing is queued, it
  picks a fresh normal picker choice and cuts to it. The skipped play is marked
  `skipped` in the history ledger: it stays for guards and audit, but is excluded
  from ranker context, ranking picks, year/style budgets and soft penalties, and
  is explicitly excluded from candidates for that pick. A skipped style anchor or
  directive reference is re-anchored to the previous unskipped play, or the
  directive is cleared if there is none.
- **Also skip current** (optional, under Energy/Style): applies the directive,
  queues its first pick and cuts the current track to it in one action instead
  of waiting for the current track to end. It keeps its pick and directive step
  to one; only that first pick is made. Its directive reference stays on the
  track that was on air when the button was pressed (it is not re-anchored to
  the earlier play).
- **Energy up / down** is a hard candidate-pool filter using the station-relative
  distribution of the analysed rows' `energy` tag. The current track's percentile
  `p` sets the target `p ± 0.20`; candidates must be at or above (up) or at or
  below (down) that quantile. The station median bounds the move: energy up never
  goes below the median and energy down never goes above it, so a low-energy
  start still reaches the upper half of the station and a compressed high-energy
  station keeps a smaller absolute step. If the qualifying pool is smaller than
  the usual escape floor the step relaxes to `0.15`, then `0.10`, and drops the
  filter for that pick if no candidates remain. The ranker scores only the
  surviving pool.
- **Change style** uses station-relative embedding distances from the reference.
  The first pick comes from the distance band between the `q75` and `q90`
  quantiles and becomes the new anchor `A`; the remaining picks must be at least
  the `q75` distance from the original reference and within the `q30` distance of
  `A`. The same ladder relaxes the band and hold before dropping the filter.
- While an energy or style directive is applied to a pick, the **year**
  penalty/budget escape, **transition** penalty and **style anchoring**
  penalty/guardrail are suppressed so they cannot fight the operator's turn. An
  unusable directive (missing reference tag/embedding) does not suppress them.
  The **artist** and **track** soft penalties and all hard guards remain.
- Fallback rotation airings are a transport fallback rather than picker picks, so
  they do not apply or consume a directive.

## Logging and diagnostics

The picked track records:

- `raw`: raw ranker logit (pre-penalty)
- `score`/`post`: post-penalty score used for selection
- `ceiling`: highest raw logit before penalties across analysed candidates
- `penalty_detail`: each active axis's cost on the chosen track (rounded to 3
  decimals), including `track`, `year`, `artist`, `style anchoring`, `transition`
  and `fragment chain` when active
- `year_escape` / `style_escape`: whether that budget's guardrail fired on this
  pick
- skipped plays in the history ledger carry `skipped: true`; they are ignored by
  the ranking context and pick penalties but still take part in live guards
- off-air synthetic airings carry `offair: true`; off-air picker choices in the
  pick ledger do too. `boundary: true` marks the track a listener joined during
  (including an off-air row that became live)
- `candidates`: count of surviving rows after rules/guards/filters/escape
- `coverage`: share of those rows that have embeddings
- `artist_rank`: the chosen track's 1-based ordinal among its own artist's
  candidates by post-penalty score
- `top`: the up-to-64 logged ranked candidates (or 8 for argmax), each with
  `id`, `artist`, `title`, `year`, `raw`, and `score`.

`spica audit` re-ranks recorded top lists under penalty variants, and
`spica simulate` replays the whole path with an in-memory history for `--steps`
picks (including `--mode argmax`, `--k`, `--temperature`, penalty toggles,
`--prevent-style-anchoring` and the budget tuning flags, `--no-chain`, and the
simulation-only `--min-p` sampler).

Before trusting a station, simulate it against the analysed store:

```sh
spica simulate --station example --steps 200
spica simulate --station example --steps 200 --mode argmax
spica simulate --station example --steps 200 --k 8 --temperature 0.5
spica simulate --station example --steps 200 --penalize-artist
spica simulate --station example --steps 200 --style-budget 8 --year-budget 8
```

The simulation replays the exact pick path with a history it appends to, and reports
artist and track gaps, label entropy against the station's own, tag/year movement,
guardrail fires, and the embedding cosine to the first pick over time. It is the
test for "does the station circle back to the same sound?" — the artist guard
prevents the same artist, not the same style, so the year and style-anchoring
budgets supply the ledger-derived movement pressure.

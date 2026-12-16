# Glossary

Product copy keeps the radio voice; code uses the plain names below. Nothing here is a
model-facing concept any more.

| Product word | Code | What it is |
|---|---|---|
| picker | `internal/picker/rank.go` | One pick: eligible tracks minus the live guards, context, score, choose. |
| candidate | `picker.Candidates` | A station's tracks after its rules and the live exclusions. |
| guards | `internal/picker/memory.go` | On air, queued, the current track plus the station's track window, the current artist plus its artist window, and the album on air. The windows are derived from the station's shape, not fixed counts. |
| station shape | `internal/picker/shape.go` | Tracks, distinct artists, distinct years and year span. Source of the derived track/artist/repeat windows and the year-escape spans, radius and cooldown. |
| context | `picker.ContextVectors` | The track on air plus the picks behind it, back to the most recent rotation (at most six); a rotation run is a gap, not context. |
| top-k | `picker.Diverse` | Sample from the k best seats, one per artist and album. Each artist's seat is drawn from its best four available songs at a fixed temperature of 1.0; the seats are then sampled with the station's temperature. |
| argmax | `picker.Draw` | Take the single best score. |
| fallback | `picker.PickNext` | A uniform draw when there is no context or too little coverage. |
| coverage | `features.Coverage` | Share of playable tracks with features, and with embeddings. |
| feature store | `internal/features`, `state/analysis.db` | The 443 low-level scalars, the 133 vector means, the year and the 256-d embedding. |
| embedding | `internal/models/ranker.go` | The context-free 256-d track vector. |
| ranker | `internal/models/ranker.go` | The published `rxavier/spica-ranker`, in float32 Go kernels. |
| rotation / pool | `internal/pool/pool.go` | The shuffled fallback playlist, with artist and album spacing. |
| standby | fallback rotation | Airings from the pool when no pick is queued: cold start, ranker failure, a restart. |
| pick | `internal/picker/pick.go` | One chosen track with its raw and post-penalty scores, the per-axis penalty costs, a year-escape flag and the ranked alternatives. |
| shelf (genres) | rollup | The operator's grouping of fine genre labels for station selection. |
| popularity | `internal/popularity`, `track_popularity` | ListenBrainz listen counts, ranked as a percentile inside the artist; a station's min/max band reads it. |
| era bucket | `internal/picker/penalties.go` | An equal-population decile of the station's known years, not a calendar decade. |
| repeat penalty | `internal/picker/penalties.go`, `Station.penalize_*` | A score reduction proportional to a recency-weighted genre, year bucket, artist or track count, on one ramp and one cap. Genre/year/artist are station toggles over the station's repeat window; the track axis is always on, keyed on the track id, and looks over twice the hard track ban. The newest pick weighs 1 and a pick `age` back weighs `0.5 ** (age/half_life)`, with the half-life derived from each window. The first repeat is never free; the artist axis stays linear because the hard artist guard spaces the airings, and the track axis is a ~1.6-logit nudge because the hard track guard admits only one airing into the soft window. |
| year escape | `internal/picker/memory.go` | Hard guard with three checkpoints: 3 picks in the same year, 4 within the station's short year span, 6 within its long span. The first matching recent suffix forces the next two picks outside a median-centred band, with a station-scaled radius, a 4–12 pick cooldown and a state reset on restart. Unknown-year tracks are not an escape unless no known-year outsider fits. |
| year unit | `internal/years/years.go` | One release (or lone recording) looked up once; `year_lookups` remembers hits and misses. |
| year wait | `internal/years/years.go` | Analysis holds back only the tracks whose year unit is still pending; there is no global coverage gate. |
| tag | `internal/features/tags.go`, `track_tags` | Spotify-style valence/energy/danceability/instrumentalness/etc. predicted from the low-level vector. |
| instrumental filter | `Station.exclude_instrumental` | Hard drop of tracks with tagger instrumentalness ≥ 0.8. |
| transition penalty | `Station.penalize_transition` | Soft score penalty on candidates far from the last aired track across energy, valence, acousticness, danceability and AB BPM, with each axis scaled by the station's IQR; BPM is folded to the nearest octave. |
| fragment chain penalty | `internal/picker/penalties.go`, `DurationCDF` | Soft logit penalty on a candidate in the station's shortest 10% of durations when the track on air is in the same tail. |

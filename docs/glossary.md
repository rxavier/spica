# Glossary

Product copy keeps the radio voice; code uses the plain names below. Nothing here is a
model-facing concept any more.

| Product word | Code | What it is |
|---|---|---|
| picker | `spica/picker/rank.py` | One pick: eligible tracks minus the live guards, context, score, choose. |
| candidate | `rank.candidates` | A station's tracks after its line-up and the live exclusions. |
| guards | `spica/picker/memory.py` | On air, queued, the current track plus the last 40 picked tracks, the current artist plus the last 11 picked artists, and the album on air. |
| context | `rank._context` | The track on air plus the picks behind it, back to the most recent rotation (at most six); a rotation run is a gap, not context. |
| top-k | `rank._draw` | Sample from the k best scores, thinned to one track per artist and album, with a temperature. |
| argmax | `rank._draw` | Take the single best score. |
| fallback | `rank.pick_next` | A uniform draw when there is no context or too little coverage. |
| coverage | `features.coverage` | Share of playable tracks with features, and with embeddings. |
| feature store | `spica/features.py`, `state/analysis.db` | The 443 low-level scalars, the year and the 256-d embedding. |
| embedding | `spica/ranker.py` | The context-free 256-d track vector. |
| ranker | `spica/ranker.py` | The published `rxavier/spica-ranker`, in numpy. |
| rotation / pool | `spica/pool.py` | The shuffled fallback playlist, with artist and album spacing. |
| standby | fallback rotation | Airings from the pool when no pick is queued: cold start, ranker failure, a restart. |
| pick | `spica/picker/schemas.py` | One chosen track and the strategy that chose it. |
| shelf (genres) | rollup | The operator's grouping of fine genre labels, used by the console filters. |
| popularity | `spica/popularity.py`, `track_popularity` | ListenBrainz listen counts, ranked as a percentile inside the artist; a station's saved popularity cut reads it. |
| era bucket | `picker/penalties.py` | An equal-population decile of the station's known years, not a calendar decade. |
| repeat penalty | `picker/penalties.py`, `Station.penalize_*` | A score reduction proportional to a recency-weighted genre, year bucket or artist count in the last 40 picks, on one ramp and one cap. The newest pick weighs 1 and a pick `age` back weighs `0.5 ** (age/12)`, normalised to 40. The first repeat is never free; the artist axis tops out near 4 logits because the guard caps an artist at four airings. |
| year dwell | `picker/year_dwell.py` | Hard guard: a tight eight-pick era run forces the next two picks outside a median-centred year band, with radius shrink, a seven-pick cooldown and a state reset on restart. Unknown-year tracks are not an escape unless no known-year outsider fits. |
| year unit | `spica/years.py` | One release (or lone recording) looked up once; `year_lookups` remembers hits and misses. |
| year wait | `spica/years.py` | Analysis holds back only the tracks whose year unit is still pending; there is no global coverage gate. |
| tag | `spica/tags.py`, `track_tags` | Spotify-style valence/energy/danceability/instrumentalness/etc. predicted from the low-level vector. |
| tag range | station browser | A transient browse filter over the tagger's seven reliable axes; rows outside it are hidden, untagged rows are hidden while any tag range is active. |
| station cut | `Station.year_from`, `min_duration`, `min_popularity`, `exclude_instrumental` | A saved hard cut applied after the line-up: year, duration, popularity and instrumentalness. Unknown values pass. |
| transition penalty | `Station.penalize_transition` | Soft score penalty on candidates whose energy/valence is far from the last aired track. |
| line-up | `config.Station`, `rules.Lineup` | The explicit artist/album/track include and exclude sets. Most specific wins: track > album > artist. |
| whole-library sentinel | `Station.has_includes` | No include anywhere means every playable track; once one exists, only included tracks play. |

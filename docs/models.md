# Trained models and training data

Spica runs two small models trained for its picker and station tags, plus one
radio sequence dataset and one tag-student dataset. All are published on Hugging
Face under `rxavier`; the application fetches pinned revisions at runtime. The
pins live in [`internal/models/model-pins.json`](../internal/models/model-pins.json),
and the analyzer/ranker boundary and licence split are described in
[`deploy/extractor/NOTICE`](../deploy/extractor/NOTICE).

## Analysis pipeline

The worker analyses each track once and stores what the picker needs:

1. **Audio from Subsonic.** The worker fetches `/rest/stream?id=…`, writes one
   temporary file and deletes it. It never reads the music directory directly.
2. **Low-level features.** `streaming_extractor_music` v2.1_beta2 (self-reports
   `music 1.0`), the Essentia commit AcousticBrainz used. The worker image builds it
   from pinned sources with a decode-once patch; the published static binary is the
   fallback for source checkouts on x86_64/i686, while arm64 has no archive and
   leaves analysis off. It reports 443 numeric scalar leaves, including all 377
   columns the ranker selects, plus the 133 vector means the ranker reads (`mfcc`,
   `gfcc`, `barkbands`, `erbbands`, `melbands`), replay gain and the audio md5. See
   [The bundled Essentia extractor](extractor.md) for the build, parity and speed.
3. **Spotify-style tags.** The small tagger predicts nine attributes from the same
   low-level features: valence, energy, danceability, instrumentalness,
   acousticness, speechiness, liveness, tempo and loudness. `liveness` and `tempo`
   are weak and unused; the rest drive the station's post-hoc tag ranges, the table's
   tag filters and the transition smoothness penalty.
4. **The embedding.** The ranker's track encoder turns `377 + 133 + year` into one
   256-d vector, stored beside the features. The 71 AcousticBrainz high-level
   classifier probabilities are not used.

The year is the other model input and has its own **MusicBrainz years** job: one
release-group lookup per album (a name search when the tags carry no MusicBrainz id),
with the album year as the fallback. Analysis holds back only the tracks whose year is
still pending, so a track is not embedded from the album year and then rebuilt; the
rest of the library is analysed normally. When a year changes afterwards, a re-embed
runs from the stored low-level vector — no second audio pass.

The ranker and tagger weights are fetched from Hugging Face into `state/models/`; the
extractor is built into the worker image (or fetched as the fallback described above).
A slice of 200 tracks is one analysis job and the rest is requeued, so the cheap jobs
interleave with a backfill. Cost, throughput and the extractor commands are in
[The bundled Essentia extractor](extractor.md).

**Coverage.** A track with features but no embedding is not scored; a track with no
features is not scored. If fewer than half of a station's candidate tracks have an
embedding, the station draws uniformly from its guarded candidates. The library page
shows both percentages and has the **Analyze** button; `POST /admin/api/jobs` with
`{"kind": "analysis"}` does the same (see [HTTP API](api.md)).

## Models

| model | Hugging Face | licence | pinned revision | role |
|---|---|---|---|---|
| next-track ranker | [rxavier/spica-ranker](https://huggingface.co/rxavier/spica-ranker) | MIT | `b31e0048` | ranks candidate tracks against recent listening context |
| tag student | [rxavier/spica-tagger](https://huggingface.co/rxavier/spica-tagger) | `other` (research use) | `df324b5f` | predicts nine Spotify-style audio attributes |

### `rxavier/spica-ranker`

A context-aware next-track ranker, not a generative model: it returns one score
per candidate track.

- **Size and shape:** 1.78M parameters, 256-d track embedding, 2-layer context
  transformer, candidate cross-attention over up to six context tracks.
- **Inputs:** 377 Essentia low-level scalars, a required 133-d vector block
  (`mfcc` 13, `gfcc` 13, `barkbands` 27, `erbbands` 40, `melbands` 40), and the
  earliest official MusicBrainz release year (encoded as standardised year plus a
  known flag; `0` means unknown). It does **not** use the 71 high-level
  classifier probabilities, artist or genre ids.
- **Training:** multi-positive in-batch objective over 1,624,446 context rows
  (1,091,481 recordings, 42 sources) from
  [`rxavier/spica-transitions` at revision `8b2fc299`](https://huggingface.co/datasets/rxavier/spica-transitions).
  The positive next track carries weight 1; other recorded successors of the
  context's anchor in the batch also receive target mass, renormalised per row.
- **Evaluation (pooled 256-candidate sets, chance = .0039):**

| evaluation | R@1 | other |
|---|---:|---|
| validation, 464,106 rows | **.0941** | macro R@1 .1008; Essentia cosine ~.01 |
| test, 229,474 rows | **.0912** | NDCG@10 .1807; macro R@1 .0977 |

  Validation R@1 by available history: one track .0853, two tracks .0996, three
  or more .1261. Cold-start (unseen artist) .0920, warm .0943, track-disjoint
  .1290.
- **In Spica:** the worker computes the embedding during analysis and stores it
  in `state/analysis.db`; the picker scores the station's eligible candidates
  with Go float32 kernels. The weights are fetched into `state/models/ranker`.
  The repo contains a numpy forward pass in the model card for standalone use.

### `rxavier/spica-tagger`

A tabular student that predicts nine continuous Spotify-style audio attributes
from the same 377 low-level scalars and 133 vector means. No audio is decoded at
inference.

- **Training data:** 273,981 recordings from
  [`rxavier/spica-tags`](https://huggingface.co/datasets/rxavier/spica-tags),
  split 80/10/10 grouped by artist.
- **Targets:** `valence, energy, danceability, instrumentalness, acousticness,
  speechiness, liveness, tempo, loudness` — Spotify's own model outputs, not
  human annotations.
- **Held-out quality:**

| target | MAE | R² | r |
|---|---:|---:|---:|
| valence | 0.102 | 0.751 | 0.867 |
| energy | 0.065 | 0.887 | 0.942 |
| danceability | 0.058 | 0.820 | 0.906 |
| instrumentalness | 0.112 | 0.744 | 0.863 |
| acousticness | 0.060 | 0.923 | 0.961 |
| speechiness | 0.026 | 0.655 | 0.810 |
| liveness | 0.099 | 0.353 | 0.595 |
| tempo | 17.774 | 0.226 | 0.476 |
| loudness | 1.677 | 0.799 | 0.894 |

  Mean R² is .684 with the vector block (up from .681 without it);
  instrumentalness gains .713 → .744 and acousticness .912 → .923, while
  danceability loses .002 and tempo .007. `tempo` and `liveness` are documented
  as weak and should not be used.
- **In Spica:** the worker runs the tagger alongside analysis and stores the
  nine outputs. Stations expose the seven reliable tags as post-hoc ranges and the
  library table shows them as columns and filters (including instrumentalness;
  the legacy `exclude_instrumental` flag loads as an instrumentalness ≤ 0.8
  range). The picker uses energy, valence, acousticness and danceability for the
  transition penalty; BPM comes directly from Essentia, not from this model's
  `tempo` target. The weights are fetched into `state/models/tagger`.
- **Licence:** the model card grants no licence over the underlying
  Spotify-derived targets; it is published for research use, not as an MIT
  artifact.

## Training datasets

### `rxavier/spica-transitions`

The next-track ranking corpus. **Licence:** MIT for the dataset; AcousticBrainz
and MusicBrainz features are CC0; station playlists/tracklists remain the
property of their stations and are included only as sequence metadata, never
audio.

- **Hugging Face:** <https://huggingface.co/datasets/rxavier/spica-transitions>
- **Pinned revision used by the shipped ranker:** `8b2fc299`
- **Rows:** 1,624,446 train, 464,106 validation, 229,474 test; catalogue
  `features/tracks.parquet` has 1,091,481 recordings and 668 columns
  (metadata + 527 low-level scalars + 133 vector means).
- **Task format:** one row is a position in a broadcast/playlist sequence: up to
  six preceding tracks (`ctx_ids`, oldest first) plus the positive next track
  (`pos_id`), with metadata arrays (`artist`, `title`, `year`, `genres`) on both
  sides. Features are not repeated in context rows; they join by id from the
  catalogue.
- **Features:** 527 `ll_*` AcousticBrainz low-level dims plus 133 vector means
  (`mfcc`, `gfcc`, `barkbands`, `erbbands`, `melbands`) stored inline in the
  catalogue. There are no high-level classifier dims. Tracks without low-level
  features are dropped; tracks with features but no vector block are kept (the
  trainer zeroes that block).
- **Sources:** 42 radio, playlist and DJ-show sources. Training rows include
  KEXP (325,664), WXYC (78,715), SRF 3 (76,478), WMBR (74,003), SRF Virus
  (72,907), NTS (61,098), The North 103.3 (59,587), Spinitron WQSV (59,580), ABC
  Double J (56,447) and BFFM (55,111). Sources include KEXP, Deezer editorial
  playlists, BBC Radio 1/2/6 Music, WXYC, ABC Triple J and Double J, NTS, WMBR,
  WFMU, KSDS, BFFM, Swiss SRF 1/3/Virus, 13 NPR Cadence stations and 13 Spinitron
  community stations.
- **Excluded source:** 89.3 The Current was deliberately left out — its tight
  rotation cost 22% on KEXP and 42% on Deezer in evaluation. ListenBrainz was
  considered and not used.
- **Splits:** whole sequences hashed with `crc32("<source>|<sequence>") % 10`;
  `< 7` train, `< 9` validation, else test (70/20/10). No sequence straddles two
  splits.
- **Assembly:** ordered sequences from each source are resolved to MusicBrainz
  recordings; years are the earliest official MusicBrainz release year (or the
  source-reported year); genres are the top six from recording → artist →
  canonical artist → alias; AcousticBrainz features are joined; plays are
  collapsed to one catalogue row per recording; contexts are built with up to
  six predecessors.
- **Training conventions:** no negatives are materialised. The recommended setup
  is in-batch negatives over positives from all rows in a batch; mining negatives
  from the same distribution and excluding recorded successors of the context's
  last track avoids a candidate-only prior.
- **Joining:** load the catalogue id→row map once and gather features per batch;
  do not expand feature vectors inline in context rows. See the dataset card for
  a Polars example using `hf://datasets/rxavier/spica-transitions`.

### `rxavier/spica-tags`

The tabular tag-student dataset. **Licence:** `other` — AcousticBrainz features
are CC0, but the Spotify-derived targets are not licensed for redistribution by
the dataset publisher; published for research use only.

- **Hugging Face:** <https://huggingface.co/datasets/rxavier/spica-tags>
- **Size:** 273,981 recordings, 9 continuous targets, 377 standardised
  low-level features, artist-grouped 80/10/10 split (seed 0).
- **Files:** `tracks.parquet` (`mbid`, `artist`, `split`, nine targets, 377
  standardised feature columns) and `meta.json` (feature order, standardisation
  mean/std and clip, target list, split seed).
- **Built from:** Spotify audio features in
  [`GD-Studio/embeat_45m_spotify_tracks`](https://huggingface.co/datasets/GD-Studio/embeat_45m_spotify_tracks)
  (by ISRC), the MusicBrainz ISRC → recording map, and AcousticBrainz low-level
  descriptors fetched by recording MBID. Of 4,043,263 MBIDs with Spotify labels,
  273,981 also have AcousticBrainz features.
- **Vector block for the shipped tagger:** the published table carries the 377
  scalar features; the shipped tagger also requires the 133 AcousticBrainz
  vector means, joined by MBID during training with `data.tags.add_vectors` and
  standardised on the training split. A future rebuild reproduces that join
  from the AcousticBrainz cache.
- **Caveats:** targets are Spotify's model outputs, not human annotations;
  `tempo` and `liveness` do not transfer well to this tabular student and should
  not be relied on. Splitting by track would leak artists; the published split
  is by artist.

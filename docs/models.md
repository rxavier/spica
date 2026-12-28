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
   from pinned sources with decode-once and portable-compiler-flags patches; the
   published static binary is the fallback for source checkouts on x86_64/i686.
   aarch64/arm64 is built from the same source in the worker image and is
   **experimental** (no published arm64 archive; validate with `compare-extractor`).
   It reports 443 numeric scalar leaves, including all 377
   columns the ranker selects, plus the 133 vector means the ranker reads (`mfcc`,
   `gfcc`, `barkbands`, `erbbands`, `melbands`), replay gain and the audio md5. See
   [The bundled Essentia extractor](extractor.md) for the build, parity and speed.
3. **Spotify-style tags.** The small tagger predicts six attributes from the same
   low-level features: valence, energy, danceability, instrumentalness,
   acousticness and loudness. They drive the station's post-hoc tag ranges, the
   table's tag filters and the transition smoothness penalty.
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
| next-track ranker | [rxavier/spica-ranker](https://huggingface.co/rxavier/spica-ranker) | MIT | `5fb2f96a` | ranks candidate tracks against recent listening context |
| tag student | [rxavier/spica-tagger](https://huggingface.co/rxavier/spica-tagger) | `other` (research use) | `bcd896ac` | predicts six Spotify-style audio attributes |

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
- **Training:** multi-positive in-batch objective over 4,213,997 context rows
  (1,590,639 recordings, 690,174 distinct MBIDs, 46 sources) from
  [`rxavier/spica-transitions` at revision `fb277fbe`](https://huggingface.co/datasets/rxavier/spica-transitions).
  The positive next track carries weight 1; other recorded successors of the
  context's anchor in the batch also receive target mass, renormalised per row.
  Low-level features use robust median / q84−q16 scaling; the vector block uses
  train-split mean/std.
- **Evaluation (pooled 256-candidate sets, chance = .0039):**

| evaluation | R@1 | other |
|---|---:|---|
| validation, 842,779 rows | **.0779** | macro R@1 .0882; Essentia cosine ~.01 |
| test, 419,180 rows | **.0756** | hit@10 .2714; NDCG@10 .1600; macro R@1 .0845 |

  Validation R@1 by available history: one track .0707, two tracks .0809, three
  or more .0967. Cold-start (unseen artist) .0708, warm .0786, track-disjoint
  .1337.
- **In Spica:** the worker computes the embedding during analysis and stores it
  in `state/analysis.db`; the picker scores the station's eligible candidates
  with Go float32 kernels. The weights are fetched into `state/models/ranker`.
  The repo contains a numpy forward pass in the model card for standalone use.

### `rxavier/spica-tagger`

A tabular student that predicts six continuous Spotify-style audio attributes
from the same 377 low-level scalars and 133 vector means. No audio is decoded at
inference.

- **Training data:** 702,325 recordings from
  [`rxavier/spica-tags` at revision `b97d25a`](https://huggingface.co/datasets/rxavier/spica-tags),
  split 559,703 train / 72,222 validation / 70,400 test, grouped by artist.
- **Targets:** `valence, energy, danceability, instrumentalness, acousticness,
  loudness` — Spotify's own model outputs, not human annotations. `liveness`,
  `tempo` and `speechiness` are dropped: not used by Spica and weak on these
  features (test R² ≈ .33, .24, .65 in the nine-target model).
- **Held-out quality:**

| target | MAE | R² | r |
|---|---:|---:|---:|
| valence | 0.097 | 0.773 | 0.879 |
| energy | 0.063 | 0.889 | 0.943 |
| danceability | 0.055 | 0.836 | 0.914 |
| instrumentalness | 0.104 | 0.775 | 0.880 |
| acousticness | 0.054 | 0.929 | 0.964 |
| loudness | 1.698 | 0.780 | 0.883 |

  Mean R² is .830 over the six targets. Dropping the three weak targets also
  improved every remaining target by +0.005–0.013. Low-level features use the
  same robust median / q84−q16 scaling as the ranker; the vector block uses the
  same train-split mean/std.
- **In Spica:** the worker runs the tagger alongside analysis and stores the
  six outputs. Stations expose all six as post-hoc ranges and the library table
  shows them as columns and filters. The
  picker uses energy, valence, acousticness and danceability for the transition
  penalty; BPM comes directly from Essentia. The weights are fetched into
  `state/models/tagger`.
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
- **Pinned revision used by the shipped ranker:** `fb277fbe`
- **Rows:** 2,952,038 train, 842,779 validation, 419,180 test; catalogue
  `features/tracks.parquet` has 1,590,639 recordings and 668 columns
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
- **Sources:** 46 radio and programme archives. Training rows include KEXP
  (324,655), WFMU (185,844), SRF 3 (171,835), BBC 6 Music (151,016), WUVT
  (128,857), SRF Virus (126,567), Spinitron WQSV (119,592), ABC Double J
  (117,890), WXYC (117,830), SRF 1 (113,530), WMBR (112,794) and BBC 2 (95,530).
  The corpus includes KEXP, BBC Radio 1/2/6 Music, WXYC, ABC Triple J and Double
  J, NTS, WMBR, WFMU (full 2000–2026 archive), KSDS, WREK, WPFW and WSLR,
  WUVT, Echoes, Hearts of Space, BFFM, Swiss SRF 1/3/Virus, 12 NPR Cadence
  stations and 13 Spinitron community stations.
- **Excluded sources:** 89.3 The Current was deliberately left out — its tight
  rotation cost 22% on KEXP and 42% on Deezer in evaluation. Deezer editorial
  playlists and Jazz24 were removed as editorial sources; BBC 1Xtra and
  the Asian Network were rejected on measured yield. ListenBrainz was considered
  and not used.
- **Splits:** whole sequences hashed with `crc32("<source>|<sequence>") % 10`;
  `< 7` train, `< 9` validation, else test (70/20/10). No sequence straddles two
  splits.
- **Assembly:** ordered sequences from each source are resolved to MusicBrainz
  recordings, with release-aware disambiguation for ambiguous keys; years are
  the earliest official MusicBrainz release year (unknown stays null); genres are
  the top six from recording → artist → canonical artist → alias; AcousticBrainz
  features are joined; plays are collapsed to one catalogue row per recording;
  contexts are built with up to six predecessors.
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
- **Size:** 702,325 recordings, 9 continuous targets, 377 standardised
  low-level features, artist-grouped 80/10/10 split (seed 0): 559,703 train /
  72,222 validation / 70,400 test.
- **Files:** `tracks.parquet` (`mbid`, `artist`, `split`, `match_method`, nine
  targets, 377 standardised feature columns) and `meta.json` (feature order,
  standardisation mean/std and clip, target list, split seed, match counts).
- **Built from:** Spotify audio features in
  [`GD-Studio/embeat_45m_spotify_tracks`](https://huggingface.co/datasets/GD-Studio/embeat_45m_spotify_tracks)
  matched by ISRC (431,223 rows) or exact normalised artist/title with year-gated
  ambiguity (271,102 rows), the MusicBrainz ISRC / recording index, and
  AcousticBrainz low-level descriptors fetched by recording MBID. Of 1,067,110
  AcousticBrainz recordings with both feature blocks, 702,325 received Spotify
  labels.
- **Vector block for the shipped tagger:** the published table carries the 377
  scalar features, standardised with the ranker's robust median / q84−q16
  scaling; the shipped tagger also requires the 133 AcousticBrainz vector means,
  joined by MBID during training with `data.tags.add_vectors`, using the vector
  stats carried from the matching ranker meta.
- **Caveats:** targets are Spotify's model outputs, not human annotations. The
  shipped model drops `liveness`, `tempo` and `speechiness`; they transfer
  poorly from these features. Splitting by track would leak artists; the
  published split is by artist.

# Spica

Spica is a self-hosted internet radio station for a music library you already own. It
plays several stations at once, each with its own rules, mounts and encoders, and it
chooses what plays next with a model trained on what real radio stations and DJs played
next — locally, with no LLM and no listener requests.

It reads the library through Navidrome's Subsonic API, keeps an index and a small
feature store, and hands Liquidsoap a queue and a fallback rotation. Nothing is written
to your music; no scrobbles are sent.

## Design

Two things shape Spica.

The first is **several stations at once**. Every station has its own Icecast mount and
its own Liquidsoap output, all live simultaneously, so switching is a player-side action
and a station never goes silent because somebody chose another one.

The second is a **deliberately trimmed feature set**, to spend almost nothing on
resources. There is no DJ voice, no shows, no jingles, and no always-on analysis stack:
the picker is rules, the live guards, and a local ranker. A station nobody is listening
to costs a decode and a rank pass, not an encode; with two stations on air the process
sits at roughly 190 MB and a few percent of one core.

## What it does

- **Several streams per station.** MP3, Opus and FLAC are independent switches per
  station, each its own encoder and mount, all fed by the same source.
- **Always on air, cheap when unheard.** The clock keeps decoding and, by default, the
  picker keeps programming; the encoder only runs while a mount is open.
- **A trained picker, not a prompt.** Up to three recent tracks are the context — the
  track on air plus the two picks behind it, stopping at the most recent rotation. The
  checkpoint accepts up to six, but training's effective context was 2–3. Every
  eligible track is scored with `rxavier/spica-ranker`; the station samples from the top
  k (or takes the argmax). No third-party API, no token bill, no request to parse.
- **Rules and live guards.** A station's genres, artists and years define what may play.
  On top of that, every pick removes what is on air (pick or rotation), everything
  queued, the last N picked tracks, the current artist plus the last N picked artists,
  and the album on air. N is not fixed: it comes from the station's own shape (see
  [Station shape](#station-shape)). A year-escape guard also forces an exit after a
  tight run of years: it is hard, not a station toggle.
- **Analysis is honest about itself.** Each track is analysed once with AcousticBrainz's
  own extractor; the picker scores the stored embedding.
  When too little of a station is analysed, it draws randomly, with the same guards —
  random with repeat guards, not "less good".
- **Repeat penalties, when you want them.** Year and artist are on by default for new
  stations; genre is off. Three independent toggles lower the score of a candidate
  whose key is common in the station's repeat window, weighted toward the newest picks.
  They never remove a track; the ranker still picks the best of what is on offer, just
  with a nudge away from the recent lane.
- **The rotation is the fallback.** By default the picker programs whenever the station
  is on air; a station can set `always_pick: false` to pick only while somebody is
  listening. The pool of the station's tracks fills the gaps (cold start, ranker
  failure, a restart), with no album adjacency and no artist within twelve placements.
  Picks are what the picker programmed, whether or not anyone heard them; rotation is
  transport. With `always_pick: false`, an artist the rotation just played is not in the
  guard until the picker itself plays it.
- **Genres and popularity are station rules.** Genres decide what may play; popularity
  is an optional band inside each artist, so a niche act is not filtered out for being
  less played than a mainstream one.

## Quick start

```sh
mkdir spica && cd spica
curl -O https://raw.githubusercontent.com/rxavier/spica/main/deploy/compose.yaml
curl -o .env https://raw.githubusercontent.com/rxavier/spica/main/deploy/.env.example
chmod 600 .env
$EDITOR .env        # the three passwords, your Navidrome address, log timezone
docker compose up -d
```

Open `http://localhost:8030`; the console is at `/admin`, with the password you put in
`SPICA_ADMIN_PASSWORD`. The first run writes `config/icecast.xml`,
`config/stations.json` and `config/spica.liq`, and starts one station called
**Everything** (`main`, so its stream is `/listen/main`) that plays the whole library.

**Where the credentials go**, all in that one `.env`, mode 600:

- `ICECAST_SOURCE_PASSWORD` — what the mixer publishes with. Written into `icecast.xml`
  on first run, so set it before the first start.
- `ICECAST_ADMIN_PASSWORD` — Icecast's own `/admin` pages.
- `SPICA_ADMIN_PASSWORD` — the console. Empty disables admin writes.
- `NAVIDROME_URL`, `NAVIDROME_USER`, `NAVIDROME_PASS` — a Navidrome account for the
  radio. The Subsonic token is minted from a salt kept in `state/` and never expires, so
  treat a leaked stream URL like a leaked password. Give the radio its own user.
- `MB_USER_AGENT` — optional contact string for MusicBrainz.

Running behind a reverse proxy, building the image yourself, and the full deployment
story: [`deploy/README.md`](deploy/README.md).

## Stations

A station is a set of rules, not a playlist:

| rule | what it does |
|---|---|
| `include_genres` | a track needs one of these labels (an empty list means the whole library) |
| `exclude_genres` | always wins over an include |
| `include_artists` | always welcome, whatever their genres |
| `exclude_artists` | never plays |
| `year_from` / `year_to` | optional bounds on the release year |
| `min_duration` / `max_duration` | optional bounds in seconds; empty means no bound |
| `pick_mode` | `topk` samples from the best k; `argmax` takes the single best |
| `pick_k` | how many candidates the sample chooses from (1–500, default 16) |
| `pick_temperature` | how flat that sample is (0.05–5, default 0.5) |
| `always_pick` | program even when nobody is listening (default on) |
| `penalize_genre` / `penalize_year` / `penalize_artist` | soft recency-weighted repeat penalties over the station's repeat window; year and artist default on for new stations |
| `min_popularity` / `max_popularity` | relative band, percentiles inside each artist (0 = least played, empty = no bound) |
| `exclude_instrumental` | hard filter: drop tracks with tagger instrumentalness ≥ 0.8 |
| `penalize_transition` | soft penalty on large five-axis tag jumps from the last aired track |

`topk` is the default because the model ranks a set of plausible continuations, not one
uniquely correct track. `argmax` is the deterministic control. Both still apply every
guard. The sample's seats are thinned to one track per artist and album first, then
topped back up from the best remaining scores, so a single record cannot occupy the
whole pool. Each artist's seat is not its argmax: in top-k mode the picker draws the
seat from the artist's best four available tracks with a fixed temperature of 1.0, so
the pool varies the song without giving an artist a second seat. That draw is static
for every station and is not a setting. `pick_temperature` still shapes the draw
across seats; it does not apply inside an artist's own top four.

If a station's rules match nothing, Spica lets it play the whole library rather than go
silent — a typo in a genre list should not take a station off air.

A soft fragment chain penalty is always on: a candidate in the station's shortest 10% of
durations pays a logit penalty when the track on air is in that same tail. Because the
tail is the station's own, a short-form station's two-minute songs are not fragments
while a long-form station's two-minute interlude is. The shortest tenth is always the
tail, whatever the absolute lengths: in a narrow library the very shortest tracks still
pay, but at half weight rather than a ban. Nothing is removed; the ranker still decides.

A station also carries the identity a player or a directory can show: `tagline`
(shown as the description in the console), `tags`, `language`, `country` and a `logo`. All are optional and edited in the console.
The tagline and tags are sent to Icecast at connect time (`icy-description` and
`icy-genre`); tags are optional, and an empty line simply omits the genre. The
logo answers at `/logo/<station>.png`, and the same fields fill `streaminfo.json`.
Changing the name, tagline or tags reconnects the mixer — a few seconds of silence
on every station — because Icecast only advertises them when the source connects;
language and country are read live and cost nothing.

### Popularity

Off by default. `min_popularity` and `max_popularity` are percentiles inside the
artist's own ListenBrainz figures: 0 is their least played track, 100 their most. The
band is a station rule, so the fallback rotation obeys it too.

An artist is ignored by the band when fewer than five of their tracks have a figure,
their ceiling is under 100 plays, or half their tracks are at zero. A band that would
leave the station with nothing is ignored as well. A track with no figure at all (no
recording MBID, or no ListenBrainz match) is unknown and passes.

### Station shape

The picker's windows are not fixed counts. The station's eligible rows define its shape
once per index rebuild: tracks, distinct artists, distinct years and the year span. From
those:

| window | formula |
|---|---|
| hard track ban | `clamp(round(sqrt(tracks)), 48, 80)` picks |
| hard artist ban | `clamp(round(sqrt(artists)), 12, 48)` picks |
| repeat-penalty window | equal to the hard track window |
| recency half-life | `round(repeat window / 3.3)` picks |
| soft track window | twice the hard track window |
| soft track half-life | `round(soft track window / 3.3)` picks |
| year-escape short span | `clamp(round(year span / 30), 1, 2)` years |
| year-escape long span | `clamp(round(year span / 10), 3, 6)` years |
| year-escape radius | `clamp(round(year span / 6), 2, 10)` years |
| year-escape cooldown | `clamp(round(artist window / 2), 4, 12)` picks |

A large station gets a longer track and artist window than a small one; a narrow year
range gets a narrower escape. These are derived, not station settings: the station's own
pool is the input.

### Repeat penalties

Temperature is not the same lever as offering fewer tracks. Raising it samples
lower-ranked tracks from the *same* neighbourhood; a repeat penalty nudges the score
away from whatever has been over-represented recently.

Three independent toggles: **genre**, **year** and **artist**. When one is on, every
candidate loses score in proportion to that key's count in the station's repeat window
(equal to the hard track window), on one shape and one cap for all three axes:

```
penalty = min(8, ramp(axis) × weighted_count_in_repeat_window)
ramp: genre 8/repeat_window, year 8/repeat_window, artist 1.0, track 2.0 (nominal)
```

A fourth axis, **track**, is not a toggle and is always on. It looks over twice the
hard track ban and is keyed on the track id, not a row's artist or year. The hard
guard means only one airing can sit in that soft window, at its far edge, where the
recency weight is ~0.8; the nominal ramp is `8/4 = 2.0` but the practical cost at
release is about **1.6 logits**. It is a nudge off a song that just left the guard,
not a ban, and it is the only axis that still works after a track has left the index.

The count is weighted by recency: the newest pick weighs 1 and a pick `age`
positions back weighs `0.5 ** (age / half_life)`, where the half-life is the station's
repeat window divided by 3.3 (15–24 picks for the current ranges; the track axis uses
its own, longer window). Weights are normalised
so the window sums to its length, which keeps the scale for an evenly spread history while
making a recent run hit much harder. The ramp is the only per-axis number: what one recent
airing costs. Genre and year cost `8 / repeat_window` per weighted airing (roughly
0.10–0.17), so they reach the cap only when a genre or era fills the window. An artist
costs **1.0**; the hard artist guard spaces an artist by the station's artist window, so
the count inside the repeat window stays bounded and the axis stays linear instead of
flattening into a ban. A track's weighted airing costs **2.0** nominally, which is
about 1.6 logits at the only airing the hard guard allows into the soft window, so the
axis stays a nudge. The first repeat is never free on any axis: that one old airing is
exactly the "bring them back yet?" question. The artist key is the guards' key, the album
artist normalised, so a `"X feat. Y"` credit counts as X. The cap bounds the penalty when
the guard ladder drops the artist window in a nearly-exhausted library, where the count
could otherwise run to the window length. The year axis uses equal-population deciles of
the station's own known years, not calendar decades.

Nothing is removed and no seats are reserved. The hard guards (the current track plus the
station's track window, the current artist plus its artist window, album adjacency) stay,
and a candidate with a high enough score can still win.
The defaults are year and artist on, genre off for new stations. A station created
before 0.20 has no explicit `penalize_year` / `penalize_artist` keys, so it gains both
penalties on upgrade; a station that sets either key explicitly keeps its value.
`pick_k` and temperature survive because older bootstrap wrote them. The simulator has
`--penalize-genre`, `--penalize-year` and `--penalize-artist`, and reports the chosen
score against the best raw score so the cost is measurable before a station changes
one.

### Year escape

The repeat penalties are local: the cheapest move is usually the adjacent bucket, so a
soft year penalty alone can move the circle instead of breaking it. The year-escape guard
is the non-local backstop. The trigger has three checkpoints over the most recent suffix:
three picks in the same year, four within the station's short span (1–2 years), and six
within its long span (3–6 years). The first matching suffix wins; the next two picks must
be more than the station's radius (2–10 years) from its median. The three- and four-pick
windows need every year; the six-pick window needs at least four known years. If that
leaves fewer than a third of the candidates (capped at 40) the radius shrinks from the
station's radius down to 2 years; if even the smallest radius is too tight the guard falls
back to the normal set rather than risking silence. Unknown-year tracks do not count as
an escape while any known-year outsider fits; they are admitted only by the last-resort
pass. A cooldown of 4–12 picks follows an escape, and the state resets on picker restart.
This guard is always on; the soft year penalty remains an optional nudge.

### Vibe filters

`exclude_instrumental` is a hard filter on the tagger's `instrumentalness`:
candidates at or above **0.8** are removed from the picker and from the fallback
rotation. It is the tagger's own instrumentalness, not a separate classifier.

`penalize_transition` is a soft score penalty against abrupt jumps from the **track
on air** (pick or rotation). Each candidate is compared on five axes: energy,
valence, acousticness, danceability and the extractor's BPM. Every axis is measured
in the station's own interquartile range, so "a normal move" is station-relative;
movement inside **0.75 IQR** is free. Beyond that, each axis contributes its excess
with weights energy 0.4, valence 0.2, acousticness 0.15, danceability 0.15 and BPM
0.1 (BPM in `log2` octaves, folded to the nearest octave so half/double counting is
the same pulse), and the weighted sum is scaled to at most 8 logits. A missing tag or BPM drops only that axis. The ranking is otherwise
untouched.

`spica audit --station <id>` re-ranks the recorded top
candidates under the old and new penalties, so the effect can be measured against
what actually aired before changing the weights.

Duration bounds are separate: they are hard filters on the station's candidate set,
like the year bounds. An unknown duration is not a veto.

## Streams

A station publishes MP3 at 192 kbit/s, Opus at 128 and FLAC lossless. They are
switches, not settings, because the mount name is the extension.

MP3 and FLAC go out at the library's own rate — `SPICA_STREAM_RATE`, 44.1 kHz by
default — so a track is not resampled on its way to a listener. Opus is the exception
at its native 48 kHz.

| codec | mount | cost |
|---|---|---|
| MP3 | `/<station>.mp3` | ~12% of a core while listened to |
| Opus | `/<station>.opus` | ~12% of a core, two thirds of MP3's bits |
| FLAC | `/<station>.flac` | ~12% of a core, ~700 kbit/s per listener |

```text
https://host/listen/example           the default stream, opened on demand
https://host/listen/example/opus      a specific one, by codec
https://host/listen/example/flac
```

The `/listen/` URLs are the ones to hand out: they open the mount if it is closed and
relay the bytes, so a client sees an always-on stream instead of a 404. The bare
`/<station>.<ext>` URLs only work while somebody already has that mount open. MP3 is the
default whenever it is on.

The relay is metadata-transparent: when a player asks for ICY metadata, the relay asks
Icecast for it and passes `icy-metaint`, `icy-br`, `icy-description`, `icy-genre`,
`icy-url` and `ice-audio-info` back, so `/listen/` and the mount show the same track.
MP3 carries `StreamTitle` as `Artist - Title`; Opus and FLAC carry the same
artist/title/album as Ogg comments. Metadata is UTF-8 on a fresh install: the
generated `icecast.xml` sets `<charset>UTF-8</charset>` so an apostrophe or an accent
is not turned into `*`. An existing install has to add that mount block (and the CORS
headers) once by hand — see the upgrade notes in [`deploy/README.md`](deploy/README.md);
until Icecast is restarted with it, it keeps its Latin-1 default and the relay forwards
the mangled title.
ICY header values are carried as Latin-1 — accents and the middle dot survive, anything
outside Latin-1 becomes `?` — which is the encoding those headers have always used.

Playlists are available in the shape each kind of player reads: `/stations.m3u` carries
`tvg-logo`, `group-title` and `radio="true"` for Kodi and IPTV clients; `/<station>.m3u`
and `/<station>.pls` are the plain one-station forms for players that do not read
playlist attributes;
`/<station>.xspf` carries the title, image and homepage. `/s/<station>/streaminfo.json`
is the radio-browser stream-meta file, and `/api/nowplaying/<station>` is a read-only
AzuraCast-shaped subset for dashboards and web players that expect one.

Changing streams regenerates `spica.liq` and restarts the mixer: a few seconds of
silence on every station, not just the edited one.

## Analysis

The analysis pass runs once per track and stores what the picker needs:

1. **Audio from Subsonic.** The worker fetches `/rest/stream?id=…`, writes one temporary
   file and deletes it. It never reads `/media`.
2. **Low-level features.** `streaming_extractor_music` v2.1_beta2 (self-reports
   `music 1.0`), the Essentia commit AcousticBrainz used. The worker image builds it
   from pinned sources with a decode-once patch (`deploy/extractor/`); the published
   static binary is the fallback for source checkouts on x86_64/i686; arm64 has no
   archive and leaves analysis off. It reports 443 numeric scalar leaves, including
   all 377 columns the ranker selects, plus the 133 vector means the ranker reads
   (mfcc, gfcc, barkbands, erbbands, melbands), replay gain and the audio md5.
3. **Spotify-style tags.** A small tagger predicts nine attributes from the same
   low-level vector: valence, energy, danceability, instrumentalness, acousticness,
   speechiness, liveness, tempo, loudness. `liveness` and `tempo` are weak and unused;
   the rest drive the station's instrumental filter and transition smoothness.
4. **The embedding.** The ranker's track encoder turns `377 + 133 + year` into one
   256-d vector, stored beside the features. The inputs are the low-level scalars,
   the vector means and the year; the 71 AcousticBrainz high-level probabilities are
   not used.

The year is the other model input, and it has its own **MusicBrainz years** job: one
release-group lookup per album (a name search when the tags carry no MusicBrainz id),
with the album year as the fallback. Analysis holds back only the tracks whose year is
still pending, so a track is not embedded from the album year and then rebuilt; the rest
of the library is analysed normally. When a year does change afterwards, a re-embed runs
from the stored low-level vector — no second audio pass.

The ranker and tagger weights come from Hugging Face. The extractor is built into the worker image
(or fetched as the fallback described above). A slice of 200 tracks is one job; the
rest is requeued, so the cheap jobs interleave with a backfill. If a feature-contract
change needs a rebuild from the saved raw extractor JSON, run
`spica-worker reflatten [--limit N] [--reset-dims]`; to compare the bundled extractor
against the published binary, use `spica-worker compare-extractor A B AUDIO...` (see
`deploy/extractor/README.md`).

**Cost.** A four-minute track takes about five or six seconds of one core, extraction
included (the bundled extractor decodes once, where the published binary decodes four
times). 100,000 tracks is roughly 160 core-hours, so run the worker with a few
processes and expect the first backfill to take days. Tracks that share audio are
extracted once, keyed by md5; a new embedding model re-embeds from stored features
without decoding
anything.

**Coverage.** A track with features but no embedding is not scored; a track with no
features is not scored. If fewer than half of a station's candidate tracks have an
embedding, the station draws uniformly from its guarded candidates. The library page
shows both percentages and has the **Analyze** button; `POST /jobs` with
`{"kind": "analysis"}` does the same.

**Before trusting the picker**, simulate it against the analysed store:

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
cosine to the first pick over time. The hard year-escape guard is live in production;
`--year-escape` turns it on for the simulator too. It is the test for "does the station circle back to
the same sound?" — the artist guard prevents the same artist, not the same style.

**arm64.** AcousticBrainz published no arm64 extractor, so analysis stays x86_64/i686.
An arm64 install runs, and picks randomly with the guards.

## Gain

A library is a pile of masters cut at different levels, and a station plays them back to
back. The extractor reports one replay gain per track; Spica turns it into a static
gain on the request, as Liquidsoap's `liq_amplify` annotation, before the crossfade.

- **Target** −14 LUFS. ReplayGain's reference is −18, so a track is lifted 4 dB from
  its reported gain.
- **Clamps.** A lift stops at +6 dB and a cut at −12 dB. The extractor reports no peak,
  so the lift is capped conservatively rather than computed from headroom.
- **No gain, no change.** A track without features plays untouched.

`SPICA_LOUDNESS=0` turns the gain off and `SPICA_LOUDNESS_TARGET` sets the target.
The +6/−12 dB clamps are fixed safety margins in `internal/config/config.go`. There is no ffmpeg
measurement job and no `loudness.db`: one source of gain, computed with the features.

## Genres and the library

Genres live in `track_genres` (canonical, with source) and `track_raw_genres` (as the
library spells it). The console merges and renames labels; a removed label is a veto a
rebuild will not put back. Genres are the station rule; file tags, MusicBrainz artist
genres and release-group genres fill the gaps, then the artist's own labels are copied
onto the last untagged tracks. File-tag inheritance runs at rebuild time (album and
artist majority); the genre job copies the artist's existing provider labels. Both use
the same frequency-and-share rule. What none of those can answer stays unknown.

The library comes from Navidrome's Subsonic API: `getAlbumList2` and `getAlbum` page the
index, which is a disposable projection. Every track keeps two names: `artist`, the
credit on the recording, and `album_artist`, the identity everything groups by — the
station rules, the guards, counts and genres.

Popularity comes from ListenBrainz and is kept in the index. The ranker does not read it
as a model input; stations use it as a relative band (see below).

## Web UI

`/` is the listening page: the station, the on-air track, the ledger, and a player for
each published stream. `/admin` is the console:

- **Stations** — rules, picker controls, stream switches, a live preview of what the
  rules select, and the artist lists.
- **Library** — what the picker knows: genres, years, popularity and analysis coverage,
  with the job button behind each number.
- **Queue** — what is on air, what's next, and the last picks with their strategy,
  raw and post-penalty scores, per-axis penalty costs, a year-escape flag, candidate
  years and the ranked alternatives.
- **Genres** — merge, add, assign and veto labels.

There is no DJ mode, no persona prompt, no listener request form and no LLM endpoint to
configure.

## API

Everything the page does is also reachable without it:

| method | path | what |
|---|---|---|
| GET | `/status` | every station: identity, on air, listeners, streams, timing, next, history, presence |
| GET | `/health` | liveness, the station ids, whether analysis is on |
| POST | `/pick/{station}` | force one pick, displacing what is waiting |
| POST | `/rebuild` | re-index Navidrome and rewrite the pools |
| POST | `/liq` | regenerate the mixer script and restart the mixer |
| POST | `/enrich` | run one enrichment pass |
| GET | `/genres`, `/aliases` | the vocabulary and the operator's aliases |
| GET | `/coverage` | genres, years, popularity, features and embeddings |
| GET/POST | `/jobs` | the job list, or queue a kind |
| GET | `/api/nowplaying`, `/api/nowplaying/{station}` | read-only AzuraCast-shaped now-playing |
| GET | `/s/{station}/streaminfo.json` | radio-browser stream-meta v2 station identity |
| GET | `/stations.m3u`, `/stations.xspf` | every station as a playlist |
| GET | `/{station}.m3u`, `/{station}.pls`, `/{station}.xspf` | one station as a playlist |
| GET | `/logo/{station}.png` | the station picture (uploaded, external, or the Spica mark) |

`/admin/*` routes back the console. `/listen/*` and `/<station>.<ext>` are the audio.

## Configuration

The `.env` next to `compose.yaml` is the whole surface; `config/stations.json` holds the
rack.

| variable | default | what |
|---|---|---|
| `NAVIDROME_URL` / `_USER` / `_PASS` | — | the Subsonic API (required) |
| `SPICA_ADMIN_PASSWORD` | — | console password; empty disables writes |
| `ICECAST_SOURCE_PASSWORD` | — | Icecast source password (the mixer) |
| `ICECAST_ADMIN_PASSWORD` | generated | Icecast's own admin pages, first run |
| `TZ` | `UTC` | container log timestamps; the console uses each browser's clock |
| `SPICA_PUBLIC_URL` | — | the address in stream URLs and links; also the first-run Icecast hostname |
| `SPICA_INDEXABLE` | `0` | allow directories to index the stations (streaminfo flags only) |
| `MB_USER_AGENT` | the project default | MusicBrainz contact |
| `SPICA_ANALYSIS` | `1` | run the feature backfill |
| `SPICA_EXTRACTOR` | bundled | path to another `streaming_extractor_music` |
| `SPICA_ANALYSIS_WORKERS` | `min(2, cpu)` | processes per analysis job |
| `SPICA_LOUDNESS` | `1` | apply the replay gain |
| `SPICA_LOUDNESS_TARGET` | `-14` | integrated loudness target |
| `SPICA_STATE` / `SPICA_CONFIG` | `./state` / `./config` | set by the compose |
| `SPICA_LISTEN` | `:8030` | internal bind-address override (default matches the container) |

`PUID`, `PGID`, `SPICA_TAG`, `ICECAST_PORT` and `SPICA_PORT` are compose settings.
The slice sizes, MusicBrainz TTL, poll cadence, gain margins, encoder idle window and
the 30 s minimum track are constants in `internal/config/config.go`; they are tuned together
rather than per install.

The station's picker controls (`pick_mode`, `pick_k`, `pick_temperature`, `always_pick`)
live in `stations.json` and are edited in the console.

## Operations

The picker is the web process; the worker is a second container that runs one job at a
time. Jobs are resumable by construction: each one recomputes what is missing when it
starts, and the sliced ones requeue the rest. Kinds are `refresh`, `musicbrainz`
(genres), `years` (release years), `popularity`, `analysis` and `reembed` (a changed
year). A refresh is queued when Navidrome reports a newer scan (`lastScan`), not only
when the track count moves, so replacements and edits are caught too. The rebuild
stores a digest of the library content; when a scan changed nothing, the analysis
store and the rotations are left alone.

The worker image (`ghcr.io/rxavier/spica:<tag>-worker`) carries the analyzer. The picker
image (`ghcr.io/rxavier/spica:<tag>`) does not, and is MIT. Analysis is on by default;
the state lives in `state/analysis.db` and `state/models/`.

A station nobody listens to is cheap: after 90 seconds without a listener the encoders
close and the picker's synthetic clock advances the station by track duration without
decoding anything, recording picks and plays as usual; a listener joining mid-track gets
the current track cue-in'ed to its position. Set `always_pick: false` on a station to
pick only while a listener is present; it still moves through its rotation off air.
Idle, the Go picker uses roughly 20 MB and a fraction of one core with two stations
(the Python 0.27 baseline was about 190 MB on a populated library; see
[`docs/performance.md`](docs/performance.md) for the measured gate). One analysis
process adds the ranker/tagger weights (~8 MB) plus the extractor's own short-lived
process.
Upgrading an existing install needs regenerating `config/spica.liq` once and restarting
the mixer so the old generated script drops its old `clock_` `output.dummy` sink — see the
upgrade note in [`deploy/README.md`](deploy/README.md).

## State

```
config/                     stations.json, icecast.xml, spica.liq
state/
  index.db                  the library index, genres, popularity, cover art
  analysis.db               the 443 scalars, the 133 vector means and the 256-d embeddings
  analysis.db.bak           one copy taken before a large prune
  models/                   the extractor, the ranker and the tagger weights
  pools/<station>.m3u       the fallback rotation
  queue/<station>.txt       the one track waiting for the mixer
  now/<station>.txt         what the mixer has on air
  history/<station>.jsonl   plays; .picks.jsonl is what the picker chose and why
  art/, logs/
```

Both ledgers are append-only but bounded. The play log keeps its newest 10,000 airings
(about a month at a typical pace) and is cut back once it passes 3.5 MB, so it holds up
to roughly 20k airings; the pick log keeps its newest 2,500 picks (about a week) and is
cut back once it passes 25 MB, so it holds up to roughly 6,000 picks. The picker only
needs the last few dozen picks, so the tails are the whole working set.

The index is disposable; the feature store is hours of CPU, so a backup should include
`state/analysis.db` (or accept a re-analysis) and `config/`. Deleting `analysis.db` is
safe: the analyzer treats it as missing and the stations fall back to random until the
backfill catches up. A prune is conservative: it runs only when at least nine in ten
stored ids are still in the playable index, it skips a refresh that lost albums, and a
batch delete first leaves one rolling `analysis.db.bak` beside the store. If you remove
more than a tenth of the library on purpose, that guard keeps the old rows; delete
`analysis.db` to force a clean re-analysis (or lower `PruneKeep` in `internal/features/features.go`).

## Further reading

- [Picker guards, penalties and raw model rankings](docs/picker-guards-and-penalties.md)
- [The bundled Essentia extractor](docs/extractor.md)
- [Trained models and training data](docs/models.md)
- [Performance](docs/performance.md)
- [Deployment](deploy/README.md)

## Licence

The picker, the station code and the ranker model are MIT. The analyzer — the Essentia
extractor it runs — is AGPL-3.0-or-later. The two ship as separate images; see
[`deploy/extractor/NOTICE`](deploy/extractor/NOTICE). The extractor is built from pinned
upstream sources with a patch in [`deploy/extractor/`](deploy/extractor/); no compiled
binary is vendored. The ranker weights are MIT and fetched at runtime. The tagger
weights are a research model trained on Spotify-derived targets (Hugging Face licence
`other`); they are fetched at runtime, not vendored, and are not an MIT artifact.

## Contributing

See [`CONTRIBUTING.md`](CONTRIBUTING.md). The tests never touch the network, a model or
a real station; the real-model parity test skips unless `SPICA_RANKER_DIR` points at a
checkpoint.

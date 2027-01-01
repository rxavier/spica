![Spica](docs/assets/spica-emblem.png)

Spica turns a music library you already own into an always-on internet radio station.
It runs several stations at once, each with its own rules, mounts and encoders, and
streams them through a web interface or any internet radio player.

It reads the library through a Subsonic/OpenSubsonic server's API, keeps an index and a
small feature store, and hands Liquidsoap a queue of requests. Nothing is written to
your music; no scrobbles are sent.

## Design

Three things shape Spica.

1. **Stations when listeners need them.** Every station has its own Icecast mount and
   Liquidsoap source controller, but the source only attaches while listeners or a warm
   start hold need it. The station timeline continues projected by wall clock, and a
   listener joining mid-song is handed the ongoing track at its current position.
2. **Minimal resource usage.** The picker is rules, live guards and a local ranker.
   After the idle grace period the encoders close and the projected timeline advances
   the station by track duration without decoding audio; the picker still keeps
   programming by default. Idle, the picker sits at roughly 20 MB and a fraction of one
   core with two stations ([performance](docs/performance.md)); an analysis process adds
   about 8 MB for the model weights plus the extractor's short-lived process.
3. **Real radio transitions.** Each track is chosen from the acoustic features
   of what came before it by a small ranker trained from the ground up on real radio
   stations' play sequences.

## What it does

- **Streams per station.** MP3 at 192 kbit/s, Opus at 128 and FLAC lossless are
  independent switches per station, each its own encoder and mount fed by the same
  source. See [Streams and station identity](docs/streams.md).
- **On air when needed, cheap when unheard.** After the idle grace without a listener
  the encoders close and the projected timeline advances the station without decoding
  audio; the picker keeps programming by default. A listener joining mid-track gets the
  current track cue-in'ed at its observed position, cutting straight to the new track
  instead of crossfading the parked old one. Encoders run only for demanded mounts.
- **Outro-aware crossfades, controlled per station.** The worker stores one compact
  loudness scan per track; the picker turns it into cue points using the station's
  preset (`off`, `gentle`, `standard`, `aggressive`) and optional intro/outro trim
  caps. Leading and trailing quiet sections are trimmed, and the next track starts where
  the current track's outro begins. Changing a station's transition policy needs no
  re-analysis. Tracks without a scan play the fixed crossfade with no gain, and the
  picker's queue, fallback rotations and projected handoffs never decode audio for
  analysis. See [Streams and station identity](docs/streams.md).
- **Trained ranker.** Each track is picked from the acoustic features of the tracks
  before it with a ranker trained from the ground up on real radio stations. The model
  is tiny and runs on any small system with minimal CPU use. See
  [Trained models and training data](docs/models.md).
- **Guards and penalties.** Hard guards and soft penalties constrain the ranker's
  choices, and admins have more controls to shape how a station moves. See
  [Picker guards, penalties and raw model rankings](docs/picker-guards-and-penalties.md).
- **Local analysis.** Acoustic features are extracted once with AcousticBrainz's
  Essentia extractor, rebuilt and patched to run as fast as possible. See
  [The bundled Essentia extractor](docs/extractor.md) and
  [Trained models and training data](docs/models.md).
- **Loudness gain.** The ffmpeg loudness scan gives each track an EBU R128
  integrated loudness and true peak, which become a static gain targeting −14 LUFS.
  Positive gain stops at the true-peak headroom below the −1 dBTP ceiling; cuts follow
  the target without a fixed clamp. `SPICA_LOUDNESS=0` turns it off,
  `SPICA_LOUDNESS_TARGET` changes the target and `SPICA_LOUDNESS_CEILING` the peak
  ceiling.

## Quick start

```sh
mkdir spica && cd spica
curl -O https://raw.githubusercontent.com/rxavier/spica/main/deploy/compose.yaml
curl -o .env https://raw.githubusercontent.com/rxavier/spica/main/deploy/.env.example
chmod 600 .env
$EDITOR .env        # the two Icecast passwords, log timezone
docker compose up -d
```

Open `http://localhost:8030`; the console is at `/admin`, where the first visit asks for
the setup token printed by `docker compose logs init` (or stored in
`state/setup-token`) and prompts you to create your admin username and password. Then
connect your Subsonic server (its
URL and an API key or username/password) on the settings page: the library is indexed
synchronously and the analysis jobs start. API key login requires an OpenSubsonic server
advertising `apiKeyAuthentication` (Navidrome 0.65+). Those credentials live in `state/settings.json`, not the
environment. The first run writes `config/icecast.xml`, `config/stations.json` and
`config/spica.liq`, and starts one station called **Everything** (`main`, so its stream
is `/listen/main`) that plays the whole library.

Give `http://localhost:8030/listen/main` to VLC, Sonos, Music Assistant or any player
that accepts an internet radio URL. Setup details, every environment variable, reverse
proxy notes and operations live in [`deploy/README.md`](deploy/README.md).

## Stations

A station is defined by wide genre rules and post-hoc year, length, popularity and
tag ranges that keep catching new tracks. The console's library table can be viewed
by artist, album or track: including or excluding a row writes a rule at that level —
track overrides beat album rules, which beat artist rules, which beat genre rules, and
excludes beat includes within one level. Track overrides are absolute, ignoring rules
and post-hoc filters; artist, album and genre rules still respect the post-hoc filters.
Sampling, repeat penalties and the transition penalty are tuned alongside. The full
rule, guard, penalty and sampling reference is in
[Picker guards, penalties and raw model rankings](docs/picker-guards-and-penalties.md);
station identity and stream controls are in [Streams and station identity](docs/streams.md).

## Web UI

`/` is the listening page: the station, the on-air track, the ledger, and a player for
each published stream. `/admin` is the console:

- **Stations** — a station list showing each station's now-playing state, rotation
  size, streams, rules and picker settings. Each card can be edited, opened at its
  queue, or copied into a new station (all rules, lineup and settings except the name
  and URL id). Each station opens into tabs: **General**
  (name, artwork, streams, listen links, transitions and deletion), **Tracks** (genre
  rules, era/length, popularity, tags and the library table, collapsed by default),
  **Picker** (sampler, repeat penalties and style flow) and **Queue** (what is
  on air, what's next, admin pick controls — skip now, energy up/down and change
  style, which stick for four picks — and the last picks with their strategy, raw
  and post-penalty scores, per-axis penalty costs, year/style-escape flags,
  candidate years and the ranked alternatives). The same pick controls are on
  each station card in the **Stations** list.
- **Jobs** — what the picker knows: genres, years, popularity and analysis coverage,
  with the job button behind each number.
- **Genres** — merge/rename labels and maintain canonical alias rules; station genre
  selection follows the canonical rollup.
- **Settings** — the Subsonic server connection (URL plus an API key or
  username/password, with a connection test and synchronous library re-index on save)
  and the admin account. Credentials live in `state/settings.json`, not the
  environment.

Everything the page does is also reachable over HTTP; the routes are listed in
[HTTP API](docs/api.md).

## Further reading

- [Picker guards, penalties and raw model rankings](docs/picker-guards-and-penalties.md)
- [Streams and station identity](docs/streams.md)
- [Trained models and training data](docs/models.md)
- [The bundled Essentia extractor](docs/extractor.md)
- [HTTP API](docs/api.md)
- [Performance](docs/performance.md)
- [Deployment and operations](deploy/README.md)
- [Internet radio clients](docs/radio-clients.md)

## Licence

The picker, the station code and the ranker model are MIT (see [`LICENSE`](LICENSE)).
The analyzer — the Essentia extractor it runs — is AGPL-3.0-or-later (full text in
[`LICENSE-AGPL-3.0`](LICENSE-AGPL-3.0)). The two ship as separate images; see
[`deploy/extractor/NOTICE`](deploy/extractor/NOTICE). The extractor is built from pinned
upstream sources with a patch in [`deploy/extractor/`](deploy/extractor/); no compiled
binary is vendored. The ranker weights are MIT and fetched at runtime. The tagger
weights are a research model trained on Spotify-derived targets (Hugging Face licence
`other`); they are fetched at runtime, not vendored, and are not an MIT artifact.

## Contributing

See [`CONTRIBUTING.md`](CONTRIBUTING.md). The tests never touch the network, a model or
a real station; the real-model parity test skips unless `SPICA_RANKER_DIR` points at a
checkpoint.

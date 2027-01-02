# Running Spica

Four containers and one first-run step. You need Docker with the Compose plugin,
a music library served by any Subsonic/OpenSubsonic server (for example Navidrome),
and about 200 MB of RAM.

## 1. Get the files

```sh
mkdir spica && cd spica
curl -O https://raw.githubusercontent.com/rxavier/spica/main/deploy/compose.yaml
curl -o .env https://raw.githubusercontent.com/rxavier/spica/main/deploy/.env.example
```

## 2. Fill in `.env`

This file holds the Icecast passwords and sits next to `compose.yaml`, so `chmod 600
.env`. Set the two Icecast passwords (or leave the `CHANGE ME` placeholders and Spica
generates random ones on first run); everything else has a working default:

```sh
# generate the two Icecast passwords
openssl rand -hex 16   # ICECAST_SOURCE_PASSWORD
openssl rand -hex 16   # ICECAST_ADMIN_PASSWORD
```

`TZ` only affects container log timestamps; the console shows each browser's own clock.

**Where the credentials go**:

- `ICECAST_SOURCE_PASSWORD` — what the mixer publishes with. Written into `icecast.xml`
  on first run; placeholders are replaced with a generated password printed by the init
  container.
- `ICECAST_ADMIN_PASSWORD` — Icecast's own `/admin` pages; placeholders are likewise
  replaced with a generated password stored in `config/icecast.xml`.
- The Spica admin username/password and the Subsonic server connection — entered in
  the console on first visit, stored in `state/settings.json` (mode 600). The admin
  password is stored as a bcrypt hash. The server API key or password is stored there in
  plaintext (the radio must use it); prefer an OpenSubsonic API key — revocable per
  player, supported by `apiKeyAuthentication` (Navidrome 0.65+) — over your account
  password. In Navidrome, create the key under your user menu → **Players & API keys**
  and give Spica its own key.
- `MB_USER_AGENT` — optional contact string for MusicBrainz.
- The optional ListenBrainz user token is entered in the console's **Settings**
  page after connecting the Subsonic server. With a token, popularity is relative
  to each artist's most played recording; without one, it uses the artist's total
  listens. Adding a token later refreshes the popularity figures.

In password mode, the radio's Subsonic token is derived from a salt kept in `state/` and
never expires, so treat a leaked stream URL like a leaked password. `state/` holds the
same secrets as the old `.env` did, so back it up accordingly. `config/` holds the
station rack; change the connection in the console's **Settings** page.

`SPICA_PUBLIC_URL` matters if you will listen from another machine: it is the address
Icecast puts in its stream URLs, and the first-run `icecast.xml` hostname is derived
from it.

## 3. Start it

```sh
docker compose up -d
docker compose logs -f picker
```

The first run writes `config/icecast.xml`, `config/stations.json` and
`config/spica.liq`, and starts one station called **Everything** (id `main`) that plays
the whole library. Nothing else is required.

Open `http://localhost:8030` for the radio and `http://localhost:8030/admin` for the
console. The first visit asks for the setup token (printed by `docker compose logs init`,
also in `state/setup-token`) and lets you create the admin username and password, then
lands on the Subsonic server connection page. Enter the server URL and either an API key or
username/password; saving tests the connection, re-indexes the library synchronously and
starts the analysis jobs. Give `http://localhost:8030/listen/main` to VLC, Sonos or
Music Assistant — that URL opens the stream on demand and survives a bitrate change.

A station can publish MP3 (192), Opus (128) and FLAC, as switches under **Stations**
in the console. Each gets its own URL:

```
http://localhost:8030/listen/main          the default stream
http://localhost:8030/listen/main/opus     one by codec
http://localhost:8030/listen/main/flac
```

## 4. Teach it your library

Connecting a Subsonic server on the settings page pages the library into a local index
synchronously and queues the analysis jobs; the connected screen points you at **Jobs**
for progress. You can create your first station in **Stations** straight away, but wait
for analysis to finish for better station definitions and picker behavior. Then:

1. **Genres** → wait for a *MusicBrainz genres* job, then merge and rename labels
   until the list makes sense to you.
2. **Stations** → edit **Everything** or add another, open the **Tracks** tab, tick the
   genres it should play, and add artists that walk outside them.
3. **Jobs** → progress and coverage are shown there; the years job resolves each
   album's first release, and the analysis job downloads the ranker weights into
   `state/models/`, uses the extractor built into the worker image, then backfills.
   Use **Recheck the library now** whenever you want to refresh the index.

## Audio analysis

Analysis is on by default. Both images are small Alpine containers with a static Go
binary (amd64 and arm64). The picker image is MIT and contains no analyzer code. The
worker runs a second image with the `spica-worker` binary and the AGPL analyzer
extractor (see `deploy/extractor/NOTICE`); it carries ffmpeg for loudness scans and no
ONNX runtime.

The analyzer runs `streaming_extractor_music` v2.1_beta2. The worker image builds it
from the pinned Essentia commit (`e3940c0`) and the same libav/fftw/taglib versions
AcousticBrainz used, with Spica's decode-once and portable-compiler-flags patches; the
recipe, patches and SHA-256 pins are in `deploy/extractor/`. It is a static binary
(x86_64, plus experimental aarch64), so the build stage needs no glibc at runtime and
is cached by Docker. The first `docker compose build` therefore takes a few minutes
longer and needs network access.

**arm64/aarch64 support is experimental.** AcousticBrainz never published an arm64
extractor, so the arm64 worker builds the pinned Essentia source locally (scalar FFTW
and libav's generic C decoder). It passes initial `compare-extractor` parity checks,
but validate it on your tracks and benchmark it before treating it as production
equivalent. Other architectures skip the extractor build and run with guarded random
picks. A source checkout without the worker image can still fetch the published
x86_64/i686 binary at runtime; arm64 needs the worker image or `SPICA_EXTRACTOR`.

The MIT ranker weights (~7 MB) and the Spotify-style tagger weights (~1.3 MB,
research licence) are fetched into `state/models/` on first use. The released ranker
uses the 377 low-level descriptors, the 133 vector means and the year; the old
high-level classifier models are not fetched or run. The tagger supplies six
attributes (valence, energy, danceability, instrumentalness, acousticness, loudness)
for the station's post-hoc tag ranges and the table's tag filters, plus the energy,
valence, acousticness and danceability transition axes; BPM comes directly from
Essentia. Set
`SPICA_EXTRACTOR=/path/to/streaming_extractor_music` to override the bundled binary.
See [`docs/models.md`](../docs/models.md) and
[`docs/extractor.md`](../docs/extractor.md) for the analysis pipeline, model
contracts and extractor measurements.

If you build locally, build two:

```sh
docker build -t ghcr.io/rxavier/spica:dev .
docker build --target worker -t ghcr.io/rxavier/spica:dev-worker .
```

Then set `SPICA_TAG=dev` so compose picks `dev` for the picker/init and `dev-worker`
for the worker.

**Upgrading an existing install to the radio-metadata release:** the new UTF-8 and CORS
blocks are written only by a fresh `init`. An existing `config/icecast.xml` keeps
Icecast's Latin-1 default, so non-Latin-1 track titles still reach players as `*` and
the relay forwards the mangled title; browser players that read ICY over CORS also stay
blocked. Add these two blocks inside `<icecast>` (before `</icecast>`) and restart the
Icecast container:

```xml
<mount type="default">
    <charset>UTF-8</charset>
</mount>
<http-headers>
    <header name="Access-Control-Allow-Origin" value="*" />
    <header name="Access-Control-Allow-Headers" value="Icy-MetaData, Range" />
    <header name="Access-Control-Expose-Headers" value="icy-metaint, icy-br, icy-description, icy-genre, icy-name, icy-url, icy-pub, ice-audio-info, content-type, content-length" />
</http-headers>
```

The startup log warns while either block is missing. The station `tagline`, `tags`,
`language`, `country` and `logo` fields are optional and need no migration.

**Upgrading an existing install to outro-aware transitions and the synthetic off-air
clock:** `config/spica.liq` is generated once and kept. A script generated before
outro-aware transitions does not call `enable_autocue_metadata()` (Liquidsoap's autocue
resolver supplies the fallback for unscanned tracks), and an old script still has its
`clock_*` `output.dummy` sink, which would run beside the picker's new off-air clock; a
script generated before the handoff fix also uses `crossfade(duration=3.0, ...)` without
the `liq_handoff` transition, so a listener joining a synthetic station hears the old
parked track while it fades out. Regenerate the script (save/apply a station in the
console, or `POST /admin/api/liq`) and restart the mixer container after updating the
picker image. The picker logs a warning at startup while `spica.liq` is missing autocue setup
or still has the old clock sink or crossfade.

## Model updates

The image ships the revisions it was tested with in `internal/models/model-pins.json`, so a
fresh deployment pins them without any setup. To move to other revisions, copy
that file to `state/models/manifest.json` and edit it:

```json
{
 "ranker": {"repo": "rxavier/spica-ranker", "revision": "5fb2f96a",
            "sha256": "c3dec77f5d10fc78..."},
 "tagger": {"repo": "rxavier/spica-tagger", "revision": "bcd896ac",
            "sha256": "c7adf352829e2626..."}
}
```

An older `analysis.db` from before the vector-block contract (version `/1`) is
migrated in place with an empty `vectors` column so it stays readable; its old rows are
not current-version features, so the worker queues a fresh analysis backfill instead of
failing. The state file wins over the image's pins. `SPICA_RANKER_REVISION` /
`SPICA_TAGGER_REVISION` override both for one run (optionally with
`SPICA_<KIND>_SHA256`); a revision pinned without a `sha256` is refused.

At startup -- and every minute in an idle worker -- the pin is synced: the
revision is downloaded into `state/models/revisions/<model>/<revision>`, its
weights are checked against `sha256` and its contract is checked before anything
live is touched, and only then is `state/models/<model>` repointed with an atomic
symlink swap (relative, so the host sees it too). A failed download or a bad hash
leaves the installed model serving. The previous revision stays on disk; the
folder it replaced is moved to `revisions/<model>/legacy-<epoch>`, not deleted.

Nothing else has to be remembered: embeddings and tags are keyed by the model, so
the worker sees that the store has no embeddings for the installed ranker and
queues a `reembed` job, and the tag version is derived from the installed tagger,
so the table has no rows for it and a `retag` job fills it. Both appear in the
console's job list.

An artifact declares its contract (`"schema": "ranker-1"` / `"tagger-2"`). The app
refuses a contract it does not know at load time, naming both sides, instead of
failing halfway through a job. Artifacts published before the field existed are
derived from their shape (a tagger carrying `vector_columns` is `tagger-2`); one
release tolerates the previous tagger contract, so the app and the artifact can be
shipped in either order.

```sh
docker compose run --rm picker spica models status
docker compose run --rm picker spica models rollback ranker
docker compose run --rm worker spica-worker reflatten --limit 100
docker compose run --rm worker spica-worker compare-extractor \
    /opt/spica-extractor/streaming_extractor_music /tmp/published/streaming_extractor_music track.flac
```

`status` prints each pin, the resolved directory, the schema and the model id.
`rollback` pins the previous revision from `state/models/history.jsonl` and syncs
it; the caches refill through the jobs above.

## Building the image yourself

`compose.yaml` runs `ghcr.io/rxavier/spica:0.47.1` for the picker and init, and
`ghcr.io/rxavier/spica:0.47.1-worker` for the worker. To build from source instead,
replace the `image:` lines in `init`, `picker` and `worker` with:

```yaml
    build: https://github.com/rxavier/spica.git#v0.47.1
```

and give the worker a `build.target: worker`. With a local clone, use the two `dev`
builds from [Audio analysis](#audio-analysis) above and set `SPICA_TAG=dev`.

## Behind a reverse proxy

Spica speaks plain HTTP: `:8030` for the app, `:8000` for audio. Caddy, nginx and
Traefik all work. Two things to know:

- The stream needs buffering off (`flush_interval -1` in Caddy, `proxy_buffering off`
  in nginx), or players stall after half a minute.
- If the proxy is on the same Docker network, give the picker
  `ICECAST_URL=http://icecast:8000` and let the proxy reach `picker:8030` — the
  published ports are only a convenience.

Audio at `:8000` is what players use; the web UI only needs `:8030`.

Spica itself serves plain HTTP. If the console is reachable beyond a trusted LAN,
terminate TLS in the reverse proxy and do not publish `:8030` directly, so admin
credentials and session cookies never cross the wire unencrypted. Set
`SPICA_PUBLIC_URL=https://…` to match the public origin; generated stream links and
the first-run Icecast hostname use it, and cookies are marked `Secure` only when the
request is HTTPS (directly or via a trusted proxy's `X-Forwarded-Proto`). The
Liquidsoap telnet port (`1234` inside the mixer container) is unauthenticated: keep
it off published ports and on the private compose network.

## Configuration

The `.env` next to `compose.yaml` is the whole surface; `config/stations.json` holds the
rack and is edited in the console.

| variable | default | what |
|---|---|---|
| `ICECAST_SOURCE_PASSWORD` | — | Icecast source password (the mixer) |
| `ICECAST_ADMIN_PASSWORD` | generated | Icecast's own admin pages, first run |
| `TZ` | `UTC` | container log timestamps; the console uses each browser's clock |
| `SPICA_PUBLIC_URL` | — | the address in stream URLs and links; also the first-run Icecast hostname |
| `SPICA_INDEXABLE` | `0` | allow directories to index the stations (streaminfo flags only) |
| `MB_USER_AGENT` | the project default | MusicBrainz contact |
| `SPICA_ANALYSIS` | `1` | run the feature backfill |
| `SPICA_EXTRACTOR` | bundled | path to another `streaming_extractor_music` |
| `SPICA_ANALYSIS_WORKERS` | `min(2, cpu)` | processes per analysis job |
| `SPICA_LOUDNESS` | `1` | apply the loudness gain |
| `SPICA_LOUDNESS_TARGET` | `-14` | integrated loudness target |
| `SPICA_LOUDNESS_CEILING` | `-1` | true-peak ceiling in dBTP for positive gain |
| `SPICA_STREAM_RATE` | `44100` | MP3/FLAC encoder rate; the library's own rate avoids resampling |
| `SPICA_STATE` / `SPICA_CONFIG` | `./state` / `./config` | set by the compose |
| `SPICA_LISTEN` | `:8030` | internal bind-address override (default matches the container) |

`PUID`, `PGID`, `SPICA_TAG`, `ICECAST_PORT` and `SPICA_PORT` are compose settings; the
model revision overrides are covered under [Model updates](#model-updates). The slice
sizes, MusicBrainz TTL, poll cadence, gain margins, encoder idle window and the 30 s
minimum track are constants in `internal/config/config.go`; they are tuned together
rather than per install. Station picker controls (`pick_mode`, `pick_k`,
`pick_temperature`, `always_pick`, penalties, cue policy and rules) live in
`stations.json`; see [`docs/picker-guards-and-penalties.md`](../docs/picker-guards-and-penalties.md)
and [`docs/streams.md`](../docs/streams.md).

## Operations

The picker is the web process; the worker is a second container that runs one job at a
time. Jobs are resumable by construction: each one recomputes what is missing when it
starts, and the sliced ones requeue the rest. Kinds are `refresh`, `musicbrainz`
(genres), `years` (release years), `popularity`, `analysis`, `loudness` (loudness
scans for cue points and gain) and `reembed` (a changed year). A refresh is queued when the server reports a newer scan (`lastScan`), not only
when the track count moves, so replacements and edits are caught too. The rebuild
stores a digest of the library content; when a scan changed nothing, the analysis store
and the rotations are left alone.

The worker image (`ghcr.io/rxavier/spica:<tag>-worker`) carries the analyzer. The picker
image (`ghcr.io/rxavier/spica:<tag>`) does not, and is MIT. Analysis is on by default;
the state lives in `state/analysis.db` and `state/models/`.

A station nobody listens to is cheap: after 90 seconds without a listener the encoders
close and the picker's synthetic clock advances the station by track duration without
decoding anything. It writes `offair: true` rows to the station history so history and
off-air guards stay complete, without touching the mixer, queue or rotation pool; a
listener joining mid-track gets the current track cue-in'ed to its position, cutting
straight from the parked source without crossfading the old track into the new stream.
Set `always_pick: false` on a station to pick only while a listener is present; it still
moves through its rotation off air.
Idle, the Go picker uses roughly 20 MB and a fraction of one core with two stations
(the Python 0.27 baseline was about 190 MB on a populated library; see
[`docs/performance.md`](../docs/performance.md) for the measured gate). One analysis
process adds the ranker/tagger weights (~8 MB) plus the extractor's own short-lived
process.

## Library and genres

Genres live in `track_genres` (canonical, with source) and `track_raw_genres` (as the
library spells it). The console merges and renames labels and keeps canonical alias
rules; station genre selection follows those canonical rollups, and the station
dropdown groups raw labels under the mapped genre. A removed
label is a veto a rebuild will not put back. Genres are the station rule; file tags,
MusicBrainz artist genres and release-group genres fill the gaps, then the artist's own
labels are copied onto the last untagged tracks. File-tag inheritance runs at rebuild
time (album and artist majority); the genre job copies the artist's existing provider
labels. Both use the same frequency-and-share rule. What none of those can answer stays
unknown.

The library comes from the Subsonic/OpenSubsonic API: `getAlbumList2` and `getAlbum` page the
index, which is a disposable projection. Every track keeps two names: `artist`, the
credit on the recording, and `album_artist`, the identity everything groups by — the
rules, the guards, counts and genres.

Popularity comes from ListenBrainz and is kept in the index: each track's listen count
plus the artist's popularity figure: either the artist's most played recording (with a
token) or total listens. The ranker does not read it as a model input; stations use it
as a post-hoc band and the table as a filter (see
[`docs/picker-guards-and-penalties.md`](../docs/picker-guards-and-penalties.md)).

## State and backups

```text
config/                     stations.json, icecast.xml, spica.liq, logos/
state/
  index.db                  the library index, genres, popularity, cover art
  analysis.db               the 443 scalars, the 133 vector means and the 256-d embeddings
  analysis.db.bak           one copy taken before a large prune
  models/                   the extractor, the ranker and the tagger weights
  pools/<station>.m3u       the fallback rotation order (picker only)
  queue/<station>.txt       the one track waiting for the mixer
  now/<station>.txt         what the mixer has on air
  history/<station>.jsonl   plays, including off-air synthetic rows marked
                            `offair`; .picks.jsonl is what the picker chose and
                            why (off-air picks also carry `offair`)
  directives/<station>.json  the active operator directive, when on air
  art/, logs/, extract/
```

On startup Spica probes that `state/` and its working subdirectories are writable and
exits with an error if they are not.

Both ledgers are append-only but bounded. The play log keeps its newest 10,000 airings
(about a month at a typical pace) and is cut back once it passes 3.5 MB, so it holds up
to roughly 20k airings; the pick log keeps its newest 2,500 picks (about a week) and is
cut back once it passes 25 MB, so it holds up to roughly 6,000 picks. The picker only
needs the last few dozen picks, so the tails are the whole working set.

`state/settings.json` holds the admin hash and the Subsonic server connection (including
its API key or password) with mode 600. `config/` and `state/` are bind mounts, so a backup
is a `tar` of those two directories.

Forgot the admin password? Clear the admin account, then open `/admin/login` again to
create a new one:

```sh
docker compose run --rm picker spica admin reset
```

This leaves `state/settings.json`'s server connection and the library index alone.
The index is disposable; the feature store is hours of CPU, so a backup should include
`state/analysis.db` (or accept a re-analysis) and `config/`. Deleting `analysis.db` is
safe: the analyzer treats it as missing and the stations fall back to random until the
backfill catches up. A prune is conservative: it runs only when at least nine in ten
stored ids are still in the playable index, it skips a refresh that lost albums, and a
batch delete first leaves one rolling `analysis.db.bak` beside the store. If you remove
more than a tenth of the library on purpose, that guard keeps the old rows; delete
`analysis.db` to force a clean re-analysis (or lower `PruneKeep` in
`internal/features/features.go`).

## Ports and stopping

`docker compose down` stops everything and keeps your data. Stations go off air when the
containers stop; nothing is written to your music library, ever.

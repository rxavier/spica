# Running Spica

Four containers and one first-run step. You need Docker with the Compose plugin,
a music library served by Navidrome (or anything that speaks Subsonic), and about
200 MB of RAM.

## 1. Get the files

```sh
mkdir spica && cd spica
curl -O https://raw.githubusercontent.com/rxavier/spica/main/deploy/compose.yaml
curl -o .env https://raw.githubusercontent.com/rxavier/spica/main/deploy/.env.example
```

## 2. Fill in `.env`

This file is where your credentials live, and it sits next to `compose.yaml`, so
`chmod 600 .env`. Three things must change, and everything else has a working default:

```sh
# generate the three passwords
openssl rand -hex 16   # ICECAST_SOURCE_PASSWORD
openssl rand -hex 16   # ICECAST_ADMIN_PASSWORD
openssl rand -hex 16   # SPICA_ADMIN_PASSWORD
```

Then set `NAVIDROME_URL`, `NAVIDROME_USER` and `NAVIDROME_PASS`. `TZ` only affects
container log timestamps; the console shows each browser's own clock.

`.env` is not quite the only place a credential lives: the radio's Subsonic token is
derived from a salt kept in `state/` and never expires, so `state/` is worth as much as
`.env` — see the credentials list in the main README.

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

Open `http://localhost:8030` for the radio, `http://localhost:8030/admin` for the
console (password: `SPICA_ADMIN_PASSWORD`), and give `http://localhost:8030/listen/main`
to VLC, Sonos or Music Assistant — that URL opens the stream on demand and survives a
bitrate change.

A station can publish MP3 (192), Opus (128) and FLAC, as switches under **Stations**
in the console. Each gets its own URL:

```
http://localhost:8030/listen/main          the default stream
http://localhost:8030/listen/main/opus     one by codec
http://localhost:8030/listen/main/flac
```

## 4. Teach it your library

In the admin:

1. **Library** → *Recheck the library now*. It pages your Navidrome library into a
   local index; a few seconds per thousand tracks.
2. **Genres** → wait for a *MusicBrainz genres* job, then merge and rename labels
   until the list makes sense to you.
3. **Stations** → edit **Everything** or add another, tick the genres it should
   play, and add artists that walk outside them.
4. **Library** → *Fetch years*, then *Analyze*. The years job resolves each
   album's first release (a name search when the tags have no MusicBrainz id); the
   analysis job downloads the ranker weights into `state/models/`, uses the
   extractor built into the worker image, then backfills. Progress and both coverage
   numbers are on the same page.

## Audio analysis

Analysis is on by default. Both images are small Alpine containers with a static Go
binary (amd64 and arm64). The picker image is MIT and contains no analyzer code. The
worker runs a second image with the `spica-worker` binary and the AGPL analyzer
extractor (see `deploy/extractor/NOTICE`); it carries no ffmpeg and no ONNX runtime.

The analyzer runs `streaming_extractor_music` v2.1_beta2. The worker image builds it
from the pinned Essentia commit (`e3940c0`) and the same libav/fftw/taglib versions
AcousticBrainz used, with Spica's decode-once patch; the recipe, patch and SHA-256
pins are in `deploy/extractor/`. It is a static x86_64 binary, so the build stage
needs no glibc at runtime and is cached by Docker. The first `docker compose build`
therefore takes a few minutes longer and needs network access.

The extractor is x86_64 only. On other architectures the build stage is skipped and
the worker falls back to the published binary, which AcousticBrainz never built for
arm64; those hosts run and pick randomly with the guards. A source checkout without
the worker image can still fetch the published binary at runtime.

The MIT ranker weights (~7 MB) and the Spotify-style tagger weights (~1.3 MB,
research licence) are fetched into `state/models/` on first use. The released ranker
uses the low-level descriptors and the year only; the old high-level classifier
models are not fetched or run. The tagger supplies the station's instrumental filter and
energy/valence transition penalty. Set
`SPICA_EXTRACTOR=/path/to/streaming_extractor_music` to override the bundled binary.

If you build locally, build two:

```sh
docker build -t ghcr.io/rxavier/spica:dev .
docker build --target worker -t ghcr.io/rxavier/spica:dev-worker .
```

Then set `SPICA_TAG=dev` so compose picks `dev` for the picker/init and `dev-worker`
for the worker.

**Upgrading from 0.19 or earlier:** `stations.json` written by an older `init` has no
`penalize_year` or `penalize_artist` keys, so those stations gain both penalties on the
first 0.20 start. `pick_k` and `pick_temperature` keep their old values because older
bootstrap wrote them. Add `"penalize_year": false` and/or `"penalize_artist": false` to a
station before upgrading if you want to keep either off.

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

**Upgrading an existing install to the synthetic off-air clock:** `config/spica.liq` is
generated once and kept. An old script still has its `clock_*` `output.dummy` sink, which
would run beside the picker's new off-air clock. Regenerate the script (save/apply a
station in the console, or `POST /liq`) and restart the mixer container after updating
the picker image. The picker logs a warning at startup while `spica.liq` still contains
that old `clock_` sink.

## Model updates

The image ships the revisions it was tested with in `internal/models/model-pins.json`, so a
fresh deployment pins them without any setup. To move to other revisions, copy
that file to `state/models/manifest.json` and edit it:

```json
{
 "ranker": {"repo": "rxavier/spica-ranker", "revision": "b31e0048",
            "sha256": "094a000bc34de34e..."},
 "tagger": {"repo": "rxavier/spica-tagger", "revision": "df324b5f",
            "sha256": "8c0efef23a589400..."}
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

`compose.yaml` runs `ghcr.io/rxavier/spica:0.27.1` for the picker and init, and
`ghcr.io/rxavier/spica:0.27.1-worker` for the worker. To build from source instead,
replace the `image:` lines in `init`, `picker` and `worker` with:

```yaml
    build: https://github.com/rxavier/spica.git#v0.27.1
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

## Ports and data

| path | what it holds |
|---|---|
| `config/` | stations, Icecast, the generated Liquidsoap script, provider keys |
| `state/` | the index, `analysis.db`, `models/`, pools, play history, queue, cover art |

Both are bind mounts, so a backup is `tar` of those two directories. `state/` also
holds `index.db`, which is rebuilt from Navidrome at any time with *Recheck the
library now*; `config/` is the part worth keeping.

## Stopping

`docker compose down` stops everything and keeps your data. Stations go off air
when the containers stop; nothing is written to your music library, ever.

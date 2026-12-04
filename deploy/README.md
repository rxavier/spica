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

Then set `NAVIDROME_URL`, `NAVIDROME_USER` and `NAVIDROME_PASS`, and `TZ`.

`.env` is not quite the only place a credential lives: the radio's Subsonic token is
derived from a salt kept in `state/` and never expires, so `state/` is worth as much as
`.env` — see the credentials list in the main README.

`SPICA_HOSTNAME` matters if you will listen from another machine: it is the host
Icecast puts in its stream URLs.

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
2. **Genres** → wait for a *Genres from Last.fm* or *MusicBrainz genres* job, then
   merge and rename labels until the list makes sense to you.
3. **Stations** → edit **Everything** or add another, tick the genres it should
   play, and add artists that walk outside them.
4. **Library** → *Analyze the sound*. The worker downloads the extractor, the Gaia
   models and the ranker weights into `state/models/`, then backfills. Progress and
   both coverage numbers are on the same page.
5. **Settings** → optional Last.fm key and MusicBrainz contact for genres and
   similarity. Neither is needed to pick.

## Audio analysis

Analysis is on by default. The picker image is the picker's half: numpy, the web stack
and nothing else, on Alpine (~200 MB) for amd64 and arm64. The worker runs a second
image, the same base plus the `spica_analyzer` package (AGPL, see
`spica_analyzer/NOTICE`); it carries no ffmpeg and no ONNX runtime.

The analyzer runs AcousticBrainz's published `streaming_extractor_music` v2.1_beta2, a
static x86_64 binary, plus MTG's beta1 Gaia chains and the MIT ranker. All three are
fetched into `state/models/` on first use (~110 MB); none is baked into the image, and
none is vendored in the repository. The extractor has no arm64 build: on an arm64 host
the worker logs the reason, and stations pick randomly with the guards.

If the extractor or the models are already in `state/models/` (a restored backup, a
mirror), the worker uses them and downloads nothing.

If you build locally, build two:

```sh
docker build -t ghcr.io/rxavier/spica:dev .
docker build --target worker -t ghcr.io/rxavier/spica:dev-worker .
```

Then set `SPICA_TAG=dev` so compose picks `dev` for the picker/init and `dev-worker`
for the worker.

## Building the image yourself

`compose.yaml` runs `ghcr.io/rxavier/spica:0.15.7` for the picker and init, and
`ghcr.io/rxavier/spica:0.15.7-worker` for the worker. To build from source instead,
replace the `image:` lines in `init`, `picker` and `worker` with:

```yaml
    build: https://github.com/rxavier/spica.git#v0.15.7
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

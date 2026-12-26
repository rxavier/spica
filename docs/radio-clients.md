# Radio clients and what they expect from Spica

Status: research note, 2026-12-08. P0–P2 below are implemented in the same change;
P3 is still a spike list. The measurements in "What a real player sees" come from the
0.20.0 instance, before the relay and charset fixes.

Scope: open-source players that accept a stream URL or playlist, plus the two
directories most of them read. The question is what they can display — station name,
description, genre, logo, now-playing track, album art — and what Spica has to put on
the wire for that to work.

Method: the client list was assembled from each project's docs/source; the "Spica
today" column was measured against a live 0.20.0 instance with `curl` and `ffprobe`
(commands and outputs in [What a real player sees](#what-a-real-player-sees)).

## Short version

- The only universally understood now-playing field is the ICY `StreamTitle`
  (`Artist - Title`). Every player below reads it; nothing else is universal.
- `/listen/<station>` — the URL Spica tells people to hand out — currently drops ICY
  metadata completely. Through that URL a player sees the station name and nothing
  else. The direct `/<station>.mp3` mount does send metadata, but only while that
  mount is already open; that on-demand gap is exactly why `/listen/` exists.
- Icecast's default charset is Latin-1, so any non-Latin-1 character in a track title
  is replaced with `*` (a curly apostrophe `’` comes through as `*`). This affects
  every client.
- Station-level identity (name, description, genre, homepage, logo) is what directories
  and playlist importers actually use. Spica sends name and homepage, but not genre or a
  real description, and every station has the same logo.
- Per-track album art has no working standard in an Icecast 2.4 stream. Clients either
  look it up themselves (Music Assistant), read a station-specific JSON API
  (AzuraCast players), or read ICY `StreamUrl` (OwnTone; needs Icecast-KH or 2.5).
  Spica already has per-track art; the gap is exposing it to those few consumers.
- The long tail of self-hosted web players and dashboards expects AzuraCast's
  `/api/nowplaying/{station}` JSON shape, not the operator `/admin/api/status`. That is
  a separate decision.

## The five metadata channels

| channel | what it carries | who reads it |
|---|---|---|
| ICY headers | `icy-name`, `icy-description`, `icy-genre`, `icy-url`, `icy-br`, `icy-pub` | most players, ExoPlayer, directories |
| ICY in-band block | `StreamTitle`, `StreamUrl`, every `icy-metaint` bytes | MP3/AAC players |
| Ogg comments | `ARTIST`, `TITLE`, `ALBUM`, … inside the stream | Opus/FLAC-capable players |
| Playlist | name, logo, group, homepage | playlist importers (Kodi, Transistor, VLC, OwnTone) |
| JSON now-playing | title, artist, album, art, duration, history | web players, dashboards, MA, HA |

The first three are *pull* metadata: the client has to ask for ICY (`Icy-MetaData: 1`)
or demux Ogg. The last two are *out-of-band*: a URL the client or directory fetches.

### ICY, precisely

- The client sends `Icy-MetaData: 1`; the server answers with `icy-metaint: N` and
  then interleaves a metadata block every N bytes.
- The block is `StreamTitle='Artist - Title';StreamUrl='…';`, NUL-padded to a multiple
  of 16. `StreamTitle` is the only field players display.
- Station headers are sent once, at connect, and are not updateable.
- If the request header is missing, Icecast sends **no** metadata at all — it cannot
  interleave bytes into the audio for a client that did not ask.
- An intermediary proxy must forward both the request header and the `icy-*` response
  headers, or the client is blind.

### Ogg/Opus/FLAC, precisely

Liquidsoap inserts metadata inside the Ogg stream (Vorbis comments: `ARTIST`, `TITLE`,
`ALBUM`, …). Icecast does not parse those, so its status page stays blank, but clients
that demux Ogg see them. Music Assistant, for example, supports "Ogg container metadata
(Vorbis comments) — Vorbis, Opus, FLAC". This is why Spica's Opus/FLAC mounts are not
metadata-free even though `send_icy_metadata=false` is correct for them.

There is a `METADATA_BLOCK_PICTURE` comment (base64 FLAC picture) that can carry cover
art in Ogg. Almost nothing displays it for live streams. Low value.

## What Spica emits today

Measured on 0.20.0:

| field | `/<station>.mp3` (Icecast direct) | `/listen/<station>` (relay) |
|---|---|---|
| `icy-name` | station name | station name |
| `icy-description` | `«name» · «codec»` | — |
| `icy-genre` | — (Icecast reports `various` internally) | — |
| `icy-url` | `https://<host>/s/<station>` | — |
| `icy-br` / `ice-audio-info` | `192` / channels+rate+bitrate | — |
| `icy-pub` | `1` | — |
| `icy-metaint` | `16000` | **missing** |
| `StreamTitle` | `Artist - Title` | **missing** |
| Ogg comments | n/a (MP3 only) | n/a |

The relay in `internal/web/listen.go` opens its own upstream request with
`client.build_request("GET", …)` and no headers, then returns a fixed header set. It
never forwards `Icy-MetaData: 1`, and it never copies `icy-metaint` or any of the other
`icy-*` headers back. The bytes it relays therefore contain no metadata.

Two smaller wire-level issues:

- Icecast's default charset for non-Ogg mounts is Latin-1. Liquidsoap sends metadata as
  UTF-8 (and even passes `charset=UTF-8` on the update), but Icecast converts it to the
  mount charset for listeners. Characters outside Latin-1 become `*`. A mount
  `<charset>UTF-8</charset>` fixes it.
- `icy-pub` is `1` because Liquidsoap's `public` defaults to true. Nothing is listed
  today (no `<directory>` in `icecast.xml`), but enabling a directory later would
  publish every station by surprise. `public=false` is the safer default.

The M3U (`/stations.m3u`) also has two client-facing bugs:

- It builds absolute URLs from `request.base_url`, so behind Caddy it emits `http://`
  links on an HTTPS site. `/admin/api/status` already solves this with `SPICA_PUBLIC_URL`;
  the playlist should too.
- It omits `radio="true"`, which is how Kodi's PVR IPTV Simple Client marks a channel
  as radio. It already has `tvg-id`, `tvg-name`, `tvg-logo` and `group-title`, so this
  is one attribute.

## The clients

"Today" means with Spica's current output. "Art" means what image they can show.

| client | platform / licence | how Spica is added | station identity | now playing | art |
|---|---|---|---|---|---|
| RadioDroid | Android, GPL-3.0 | radio-browser, or typed URL | name, logo, tags, codec, bitrate from directory; `icy-*` for typed URLs | `StreamTitle`, split on `" - "` | station logo |
| Transistor | Android, MIT | raw URL, M3U, PLS | name/image/subtitle stored locally per station | ExoPlayer ICY (`StreamTitle` → media session) | local station image |
| Shortwave | Linux, GPL-3.0 | radio-browser | name, logo, homepage, bitrate | ICY title/artist, auto-record | station logo |
| VLC | desktop, GPL-2.0+ | URL, M3U/PLS, built-in Icecast directory | `icy-name`, `icy-genre`, `icy-br` | `StreamTitle` | none |
| mpv | desktop, GPL-2.0+ | URL | `icy-*` in `metadata` | `icy-title` property | none (MPRIS scripts can carry art) |
| MPD + clients | desktop/server, GPL-2.0+ | URL, `icy-metadata yes` | limited; only `Title` is documented | `StreamTitle` → `Title` (whole line) | none |
| Strawberry | desktop, GPL-3.0+ | URL, Icecast directory | `icy-name` | parses `Artist - Title` | none for streams |
| Rhythmbox | desktop, GPL-2.0+ | URL | station editor fields | ICY title | none |
| Goodvibes | desktop, GPL-3.0+ | URL only | `icy-name` | ICY in notifications/MPRIS | none |
| Kodi + PVR IPTV Simple | HTPC, GPL-2.0+ | M3U | `tvg-name`, `tvg-logo`, `group-title`, `radio="true"` | ICY in player OSD | channel logo |
| OwnTone | server, GPL-2.0+ | M3U/URL | M3U name, `icy-name` | ICY `StreamTitle` | **`StreamUrl` image or JSON key** |
| Music Assistant | server, Apache-2.0 | provider/direct URL | provider data or `icy-*`, station logo fallback | ICY, HLS, Ogg comments; requires `Artist - Title`; artwork lookup | **yes, via lookup**; `StreamUrl` proposal discussed |
| Volumio | Pi/desktop, GPL-3.0 core | webradio / radio-browser | icon + fields from directory | ICY, uneven for user-added streams | station icon |
| moOde | Pi, GPL-3.0 | webradio | station logo | ICY | station logo |
| Streamtuner2 | desktop, GPL-2.0+ | Xiph YP, radio-browser | directory fields | some ICY title display | directory icon |
| AzuraCast public player | web, AGPL-3.0+ | its own API | `/api/nowplaying/{station}` | JSON: title/artist/art/elapsed | **JSON `now_playing.song.art`** |
| icecast-metadata-player | web lib, MIT | URL in JS fetch | request headers | in-browser ICY + Ogg | app's job |
| RadioPlayer (jailsonsb2) | web, open source | AzuraCast/Zeno API | station from API | JSON + `albumArt` | **JSON** |
| Home Assistant | home automation, Apache-2.0 | `radio_browser` or URL | none from stream | no ICY parser for arbitrary URLs | none |
| radio-browser.info | directory, open source | submission/check | name/url/homepage/favicon/tags/codec/bitrate, `icy-*` headers, `streaminfo.json` | per-check | `favicon` / `icy-logo` |
| Xiph Icecast directory | directory | Icecast `<directory>` | name/genre/description | no | no |

Two conclusions from the table:

1. **No client reads per-track art out of ICY on Icecast 2.4.** OwnTone is the only
   client here with a documented, standard-ish in-band art path (`StreamUrl`), and it
   needs the server side to send it. Music Assistant and the AzuraCast-style players
   get art from a lookup or an API, not from the stream.
2. **The station logo is the most-consumed image.** Directories, Kodi, Shortwave,
   RadioDroid, Volumio, M3U importers — all use a station-level image. Spica answers
   every station with the same Spica mark today.

## What individual clients actually do

- **RadioDroid** parses `StreamTitle` by splitting on `" - "` into artist and track,
  and uses radio-browser for name/logo/tags. Its source is the clearest statement of
  the de-facto format:

  ```java
  title = rawMetadata.get("StreamTitle");
  String[] artistAndTrack = title.split(" - ", 2);
  ```

  `Artist - Title` is therefore the contract; `Artist - Title - Album` would put the
  album in the title.

- **Transistor** is BYOS: it stores a name, image and subtitle per station and plays a
  raw URL or M3U/PLS. Playback goes through ExoPlayer/Media3, which parses ICY by
  default, so `StreamTitle` becomes the media-session title even though Transistor has
  no now-playing UI of its own.

- **VLC, mpv, MPD, Strawberry** are the desktop engines. VLC/ffmpeg expose every
  `icy-*` header as a tag; mpv exposes `icy-title`; MPD maps `StreamTitle` to `Title`
  only. None of them look up album art for a radio stream. Strawberry's issue tracker
  has the exact example: a stream sending `Artist - Title - Album` is read as
  `Artist - Title`.

- **Kodi** is a playlist client: `tvg-logo` is the channel logo, `group-title` is the
  group, and `radio="true"` makes it a radio channel rather than a TV one. ICY is
  displayed by Kodi's player, not by the PVR UI.

- **OwnTone** is the richest free client for this. It reads the M3U name, then the ICY
  `StreamTitle`; if `StreamUrl` points at an image it uses it as artwork, and if it
  points at JSON it can extract `duration` and `artwork` keys via settings. It also
  accepts an external `PUT /api/queue/items/now_playing?title=…&artwork_url=…` if the
  stream has nothing.

- **Music Assistant** is the most important consumer in this house. It reads ICY, HLS
  EXTINF, Ogg comments and legacy SHOUTcast v1, and its artwork page says the
  `Artist - Title` format "is required". When the track matches, it prefers single
  artwork, then album, then artist imagery; otherwise it shows the station logo. It
  also has an AzuraCast provider that consumes the AzuraCast API.

- **Azuracast-shaped players** expect
  `now_playing.song.{title,artist,album,art}`, `now_playing.elapsed`,
  `now_playing.duration`, `listeners.current`, `live.is_live` and a stream URL. This is
  the de-facto JSON contract for self-hosted radio, in the same way `Artist - Title`
  is the de-facto text contract.

- **radio-browser.info** is the directory behind RadioDroid, Shortwave, Volumio and
  many others. Its station check struct is explicit: `name`, `description`, `tags`,
  `countrycode`, `homepage`, `favicon`, `codec`, `bitrate`, `public` are read from the
  stream headers. It also has a stream-meta extension: the indexer reads
  `icy-logo`, `icy-country-code`, `icy-language-codes`, `icy-index-metadata`, and
  falls back to `<icy-url>/streaminfo.json` with the same fields. That is a documented
  way to hand a directory correct station identity without being listed in it first.

## What a real player sees

Against the live instance, with `ffprobe` (the ffmpeg tag stack VLC/mpv use):

```console
$ ffprobe -show_entries format_tags https://<host>/<station>.mp3
TAG:Icy-Br=192
TAG:Icy-Description=«name» · MP3 192k
TAG:Icy-Name=«name»
TAG:Icy-Pub=1
TAG:Icy-Url=https://<host>/s/<station>
TAG:StreamTitle=Artist*s Name - Track Title
```

The library spells the artist with a U+2019; it came out as `*`
because the mount is Latin-1. The same URL with the relay instead:

```console
$ ffprobe -show_entries format_tags https://<host>/listen/<station>
TAG:Icy-Name=«name»
```

The raw ICY block confirms the format and the loss:

```text
StreamTitle='Artist*s Name - Track Title';
```

and the status JSON shows the same string, plus `genre: "various"` and
`server_description` stored as `«name» Â· MP3 192k`.

## Recommendations, in order

### P0 — correctness (small, self-contained)

1. **Make the relay metadata-transparent.** Forward `Icy-MetaData: 1` upstream when the
   client asked for it, and copy `icy-metaint`, `icy-br`, `icy-genre`,
   `icy-description`, `icy-url`, `icy-pub` and `ice-audio-info` onto the relay
   response. Without this, the URL in the README, the M3U files and every "paste this
   into your player" instruction gives a player no track info at all.
2. **Declare UTF-8 on the mounts.** Add
   `<mount type="default"><charset>UTF-8</charset></mount>` to the generated
   `icecast.xml`, and handle existing installs (insert the block if absent, preserve
   the rest of the file). Verify with an artist whose name has an apostrophe or an
   accent.
3. **Fix the M3U** to build from `SPICA_PUBLIC_URL` (falling back to `base_url`) and add
   `radio="true"`. Optionally add a `.pls` and an `.xspf`; both are cheap and some car
   units/Sonos/VLC imports ask for them, and XSPF can carry `<image>`.

### P1 — station identity (medium)

4. **Give a station a description, tags, language, country and logo.** `stations.json`
   currently has only `id` and `name`. Optional fields; the tag line is explicit and
   an empty one omits the genre.
5. **Use them on the wire.** `output.icecast` already supports `genre`, `description`,
   `url` and `public`; set `genre`/`description` from the station, keep `url` at
   `/s/<id>`, and set `public=false` unless a directory is deliberately enabled.
6. **Serve a per-station logo.** `/logo/{id}.png` is a stable URL but returns the Spica
   mark for everyone. Accept an upload, keep the mark as the fallback, and use the same
   URL in the M3U, the page head (per-station favicon + `og:image`) and
   `/admin/api/status`.
7. **Publish `streaminfo.json`.** `GET /s/{id}/streaminfo.json` with
   `icy-name`, `icy-description`, `icy-genre`, `icy-logo`, `icy-language-codes`,
   `icy-country-code` and `icy-index-metadata` is the documented radio-browser
   extension. It costs one small handler and gives directories the right fields without
   an Icecast mount block or restart.
8. **Open Graph on `/s/{id}`.** `og:title` = station, `og:description` = what is on
   air, `og:image` = current cover (or logo). Link unfurls get the track that is
   playing, and clients that scrape the `icy-url` page (VLC-adjacent tools, link
   previews) get a picture.

### P2 — rich clients (medium, needs a decision)

9. **Add a now-playing JSON contract.** `/admin/api/status` already has artist, title,
   album, art, logo, streams, listeners and presence. Add `elapsed`, `duration`,
   `started_at`, `history` and `next`; they are all computable from the ledger and the
   index. Then
   decide whether to also expose an **Azuracast-compatible**
   `/api/nowplaying/{station}` subset. That one shape unlocks a lot of existing web
   players and dashboards (Gladys, StationSite-style probes, AzuraCast-derived
   players) and is the closest thing the ecosystem has to a standard. The cost is
   pretending to be another product; a separate, clearly-named compatibility route
   (`/api/compat/azuracast/nowplaying/{id}`) keeps it honest.
10. **CORS on the relay.** If a third-party web player should read ICY in the browser
    (`icecast-metadata-player`), the relay has to allow the `Icy-Metadata` request
    header and expose `icy-metaint`. Also add the same headers to the direct mount if
    browser ICY matters.
11. **Optional `/status-json.xsl` shim.** Some self-hosted tools probe Icecast's
    status endpoint. Spica could answer with an Icecast-shaped JSON, or simply proxy
    Icecast. Only worth it if a specific tool is wanted.

### P3 — experiments (do not start here)

12. **`StreamUrl` per-track art.** The only in-band art channel, and only with
    Icecast-KH or the 2.5 series; Liquidsoap's discussion is explicit that 2.4 cannot
    send it. OwnTone and a proposed Music Assistant change would use it. Swapping the
    Icecast image is a real cost, so treat it as a spike, not a feature.
13. **`METADATA_BLOCK_PICTURE` in Ogg.** Technically possible; effectively no live
    client displays it.
14. **Directory listings.** radio-browser submission and the Xiph YP
    (`<directory>` in `icecast.xml`) are opt-in discoverability, not metadata. They
    require a public URL and are wrong for a private/LAN-only install. If offered, add
    `icy-do-not-index`/`public=false` controls with clear wording.

## Things not worth doing

- Putting album/artist in `StreamTitle` as well. The format is a contract with a
  hyphen; extra fields break the split in RadioDroid and Strawberry.
- Chasing per-track art in ICY on Icecast 2.4. It does not exist in the protocol
  version Spica ships.
- A custom "Spica provider" for Music Assistant. MA already reads ICY and Ogg; the
  relay fix and UTF-8 make it work.
- Sending metadata to the relay's own browser player. Spica's page polls `/live`; it
  does not need ICY and fixing the relay is for third-party clients.

## What landed

- The relay forwards `Icy-MetaData` upstream and copies `icy-metaint`, `icy-br`,
  `icy-description`, `icy-genre`, `icy-url`, `icy-pub` and `ice-audio-info` back;
  ICY response headers are carried as Latin-1 (accents and `·` survive; anything
  outside Latin-1 becomes `?`) and stripped of CR/LF. CORS is served on `/listen/*`,
  including preflight.
- `icecast.xml` carries `<mount type="default"><charset>UTF-8</charset></mount>` and
  global CORS headers. Only fresh installs get this from the code; an existing
  deployment applies the same two blocks once by hand (see `deploy/README.md`), and
  the startup log warns while either is missing.
- `/stations.m3u` uses the public URL, adds `radio="true"` and the first genre as the
  group. `/{station}.m3u` and `/{station}.pls` are the plain one-station forms;
  `/{station}.xspf` and `/stations.xspf` carry title, image and homepage.
- Stations accept `tagline` (the console calls it the description), `tags`,
  `language`, `country` and a logo (uploaded or an absolute URL). `output.icecast`
  sends `genre` (from tags; empty omits it) and `description`, and
  sets `public=false`;
  `/logo/{station}.png` serves the picture (or the Spica mark; the URL always ends
  in `.png`, the Content-Type follows the uploaded file);
  `/s/{station}/streaminfo.json` carries the radio-browser fields with indexing off by
  default (`SPICA_INDEXABLE=1` opts in); the station page has a per-station favicon and
  Open Graph tags, with the current cover as `og:image`.
- `/admin/api/status` adds identity, `next`, `elapsed`, `duration`, `started_at`,
  `history` and per-stream URLs. `/api/nowplaying` and `/api/nowplaying/{station}` expose
  the read-only AzuraCast-shaped subset for players and dashboards.

Deliberately not done: the `/status-json.xsl` shim (no client here needs it), per-station
`<http-headers>` in `icecast.xml` (it would couple a station edit to an Icecast restart;
`streaminfo.json` carries the same fields), and everything under P3.

## Sources

- Icecast 2.4 config: mount `<charset>`, `<http-headers>`, `<directory>`.
- Liquidsoap `output.icecast`: `name`, `description`, `genre`, `url`, `public`,
  `send_icy_metadata`, Ogg metadata is in-stream.
- Music Assistant: artwork and radio metadata pages; ICY/Ogg/HLS parsing; artwork
  lookup and station-logo fallback.
- OwnTone: "Radio Streams" — `StreamUrl` as image or JSON, M3U name, custom
  `now_playing` API.
- radio-browser API: station struct and stream-meta `icy-*` / `streaminfo.json`.
- AzuraCast: `/api/nowplaying/{station}` field names.
- Client sources/docs: RadioDroid `StreamLiveInfo`, Transistor README, Kodi
  `pvr.iptvsimple`, Strawberry issue #1023, Shortwave/Goodvibes docs, VLC Icecast
  directory, ExoPlayer `IcyHeaders`, `icecast-metadata-js`.

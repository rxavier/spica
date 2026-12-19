# Streams and station identity

Spica publishes each station as live Icecast streams and describes them to players,
directories and playlists. This document covers the mounts, listener URLs, audio
metadata, station identity fields and replay gain. The full route list is in
[HTTP API](api.md), and client-specific behaviour is in
[Internet radio clients](radio-clients.md).

## Stream codecs and mounts

A station publishes MP3 at 192 kbit/s, Opus at 128 kbit/s and FLAC lossless. They are
independent switches, not bitrate settings: the mount name is the extension.

MP3 and FLAC go out at the library's own rate — `SPICA_STREAM_RATE`, 44.1 kHz by
default — so a track is not resampled on its way to a listener. Opus is the exception
at its native 48 kHz.

| codec | mount | cost while listened to |
|---|---|---|
| MP3 | `/<station>.mp3` | ~12% of a core |
| Opus | `/<station>.opus` | ~12% of a core, two thirds of MP3's bits |
| FLAC | `/<station>.flac` | ~12% of a core, ~700 kbit/s per listener |

The `/listen/` URLs are the ones to hand out: they open the mount if it is closed and
relay the bytes, so a client sees an always-on stream instead of a 404. The bare
`/<station>.<ext>` URLs only work while somebody already has that mount open. MP3 is
the default whenever it is on.

```text
https://host/listen/example           the default stream, opened on demand
https://host/listen/example/opus      a specific one, by codec
https://host/listen/example/flac
```

## Metadata and relay

The relay is metadata-transparent: when a player asks for ICY metadata, the relay asks
Icecast for it and passes `icy-metaint`, `icy-br`, `icy-description`, `icy-genre`,
`icy-url` and `ice-audio-info` back, so `/listen/` and the mount show the same track.
MP3 carries `StreamTitle` as `Artist - Title`; Opus and FLAC carry the same
artist/title/album as Ogg comments.

Metadata is UTF-8 on a fresh install: the generated `icecast.xml` sets
`<charset>UTF-8</charset>` so an apostrophe or an accent is not turned into `*`. An
existing install has to add that mount block (and the CORS headers) once by hand — see
the upgrade notes in [`deploy/README.md`](../deploy/README.md); until Icecast is
restarted with it, it keeps its Latin-1 default and the relay forwards the mangled
title.

ICY header values are carried as Latin-1 — accents and the middle dot survive,
anything outside Latin-1 becomes `?` — which is the encoding those headers have always
used.

## Playlists and stream metadata

Playlists are available in the shape each kind of player reads:

- `/stations.m3u` — every station, with `tvg-logo`, `group-title` and `radio="true"`
  for Kodi and IPTV clients.
- `/<station>.m3u` and `/<station>.pls` — plain one-station forms for players that do
  not read playlist attributes.
- `/<station>.xspf` — one station with its title, image and homepage.
- `/s/<station>/streaminfo.json` — the radio-browser stream-meta file.
- `/api/nowplaying/<station>` — a read-only AzuraCast-shaped subset for dashboards and
  web players that expect one.

Station logos answer at `/logo/<station>.png`. The URL always ends in `.png`; the
response is the uploaded or external picture when one is set, otherwise the Spica mark.

## Station identity

A station carries the identity a player or directory can show: `tagline` (shown as the
description in the console), `tags`, `language`, `country` and a `logo`. All are
optional and edited in the console.

The tagline and tags are sent to Icecast at connect time (`icy-description` and
`icy-genre`); tags are optional, and an empty line simply omits the genre. The same
fields fill `streaminfo.json`. Changing the name, tagline or tags reconnects the mixer
— a few seconds of silence on every station — because Icecast only advertises them when
the source connects. Language and country are read live and cost nothing.

Changing the set of streams also regenerates `spica.liq` and restarts the mixer: a few
seconds of silence on every station, not just the edited one.

## Transitions and cue points

Tracks played from the picker queue go through Liquidsoap's `autocue` metadata
resolver. It reads the track's momentary loudness with FFmpeg's EBU R128 filter and
sets `liq_cue_in`, `liq_cue_out`, `liq_fade_*` and `liq_cross_*` on the request, so the
mixer trims leading and trailing silence and starts the next track at the current
track's outro instead of counting down from the file end. The overlap is capped at
six seconds by autocue's own default.

- **Spica's gain wins.** `settings.autocue.amplify_behavior := "ignore"` keeps the
  ReplayGain value from the analysis pass; a track without features still plays
  untouched.
- **The fallback rotation opts out.** Rotation tracks carry `liq_disable_autocue="1"`.
  A playlist resolves its head even when its station is off air, and the synthetic
  off-air clock rotates the pool without playing audio; without the marker the mixer
  would decode the pool head for analysis while nobody is listening. The rotation
  keeps the fixed three-second crossfade.
- **Synthetic handoffs opt out too.** When a listener joins an empty station, the
  current synthetic track is queued with `liq_cue_in` at its elapsed position,
  `liq_handoff` so the parked track is skipped, and `liq_disable_autocue` so the
  handoff never waits for loudness analysis. The next picker pick is analysed while
  the handoff track plays; the already-resolved rotation head covers a join near the
  end of a track.
- Only one request is prefetched ahead (`settings.request.prefetch := 1`) instead of
  the two autocue asks for, so an off-air station does not resolve extra rotation
  tracks. One is enough to analyse the next track while the current one plays.

## Replay gain

A library is a pile of masters cut at different levels, and a station plays them back
to back. The extractor reports one replay gain per track; Spica turns it into a static
gain on the request, as Liquidsoap's `liq_amplify` annotation, before the crossfade.

- **Target** −14 LUFS. ReplayGain's reference is −18, so a track is lifted 4 dB from its
  reported gain.
- **Clamps.** A lift stops at +6 dB and a cut at −12 dB. The extractor reports no peak,
  so the lift is capped conservatively rather than computed from headroom.
- **No gain, no change.** A track without features plays untouched.

`SPICA_LOUDNESS=0` turns the gain off and `SPICA_LOUDNESS_TARGET` sets the target. The
+6/−12 dB clamps are fixed safety margins in `internal/config/config.go`. The gain comes
from the same feature pass as the rest of the analysis; there is no separate loudness
measurement job.

## Related docs

- [HTTP API](api.md)
- [Internet radio clients](radio-clients.md)
- [Deployment and operations](../deploy/README.md)
- [The bundled Essentia extractor](extractor.md)

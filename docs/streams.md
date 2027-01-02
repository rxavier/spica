# Streams and station identity

Spica publishes each station as live Icecast streams and describes them to players,
directories and playlists. This document covers the mounts, listener URLs, audio
metadata, station identity fields, transitions and loudness gain. The full route list is in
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
response is the uploaded or external picture when one is set, otherwise the Spica mark
with the station name over translucent bars across its middle.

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

The worker stores one compact loudness scan per track during analysis: EBU R128
momentary loudness at 10 Hz from FFmpeg's `ebur128` filter (with frame timestamps),
held as 16-bit values in `analysis.db` (`track_loudness`). That is a one-time pass;
`loudness` is also a background job that backfills tracks analysed before loudness
scans existed. When a track has no scan, the picker disables Liquidsoap's autocue on
the request and plays it with the fixed crossfade and no gain, so live playback
matches the off-air clock and handoff without decoding audio on the mixer.

For a scanned track, the picker applies the station's cue policy and annotates each
request with Liquidsoap's cue metadata (`liq_autocue`, `liq_cue_in`, `liq_cue_out`,
`liq_fade_*`, `liq_cross_*`). Liquidsoap honours those annotations directly and
disables autocue for that request, so the mixer no longer decodes audio to find the
cue points and changing a station's policy takes effect on the next queued track
without re-analysing anything. The calculation follows Liquidsoap 2.4.6's internal
autocue algorithm and defaults, so the standard preset produces the same cue points
the mixer used to compute itself.

Station controls live in the console's **Transitions** panel and in `stations.json`:

| field | default | what it does |
|---|---|---|
| `cue_preset` | `standard` | `off`, `gentle`, `standard` or `aggressive`: thresholds for quiet intros/outros, the outro cross point, the maximum overlap (6 s standard, 8 s aggressive) and whether long sustained endings are protected |
| `cue_max_intro_trim` | no cap | optional maximum seconds trimmed from the start of a track |
| `cue_max_outro_trim` | no cap | optional maximum seconds trimmed from the end of a track |
| `cue_max_overlap` | preset | optional maximum crossfade overlap in seconds |

The caps are for protecting long quiet codas or uniformly quiet material from aggressive
presets. Because the thresholds are relative to each track's own integrated loudness, a
quiet master is not trimmed just for being quiet; `gentle` keeps more quiet music, and
`off` reintroduces the fixed three-second crossfade.

- **Spica's gain still wins.** `settings.autocue.amplify_behavior := "ignore"` keeps
  the picker's `liq_amplify` annotation; a track without a loudness scan plays
  untouched until the backfill reaches it.
- **Fallback rotation.** Rotation tracks are queued by the picker through the same
  request queue as picks, with the same picker-computed cues. A track without a scan
  carries `liq_disable_autocue="1"` instead, so the mixer does not decode it for
  analysis while it waits to air. The picker queue uses the same opt-out for unscanned
  tracks, keeping the live queue and off-air clock cue durations identical.
- **Synthetic handoffs.** When a listener joins an empty station, the current synthetic
  track is queued at its elapsed position with the cue-out and fades preserved,
  `liq_handoff` so the parked track is skipped, and `liq_disable_autocue` so the handoff
  never waits for analysis. The synthetic clock also uses the effective cued duration,
  not the raw catalog duration. The off-air clock itself only advances state and writes
  `offair: true` rows to the station history and pick ledger; it never touches Icecast,
  Liquidsoap, the mixer queue or the rotation pool. A station is on air for admin
  controls only while its
  mount is live and at least one listener is connected; an off-air synthetic station
  accepts no pick controls and does not evaluate directives.
- Only one request is prefetched ahead (`settings.request.prefetch := 1`) instead of
  the two autocue asks for. One is enough to analyse the next request while the current
  track plays.

## Gain

A library is a pile of masters cut at different levels, and a station plays them back
to back. The worker's loudness scan already measures each track's EBU R128 integrated loudness
and true peak with ffmpeg; Spica turns those into a static gain on the request, as
Liquidsoap's `liq_amplify` annotation, before the crossfade. Changing the gain target or
peak ceiling needs no re-analysis.

- **Target** −14 LUFS: gain is `target − integrated loudness`.
- **True-peak headroom.** Positive gain stops at `ceiling − true peak`; the default
  ceiling is −1 dBTP. Cuts are not clamped — the target decides them.
- **No scan, no gain.** A track whose loudness scan has not been computed yet plays
  untouched until the `loudness` job processes it. There is no fallback to the
  Essentia extractor's legacy ReplayGain value.

`SPICA_LOUDNESS=0` turns the gain off, `SPICA_LOUDNESS_TARGET` changes the target and
`SPICA_LOUDNESS_CEILING` changes the true-peak ceiling. The gain comes from the same
ffmpeg scan as the cue points; the Essentia extractor still reports its own ReplayGain
for its feature rows, but the picker does not use it.

## Related docs

- [HTTP API](api.md)
- [Internet radio clients](radio-clients.md)
- [Deployment and operations](../deploy/README.md)
- [The bundled Essentia extractor](extractor.md)

# HTTP API

Everything the listening page and console do is also reachable over HTTP. Routes are
served by the picker process on the same port as the web UI (`:8030` by default).
Station streams and listener relays are described in [Streams](streams.md).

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
Job kinds for `POST /jobs` include `refresh`, `musicbrainz`, `years`, `popularity`,
`analysis`, `envelopes` and `reembed`; for example:

```sh
curl -X POST http://localhost:8030/jobs \
    -H 'Content-Type: application/json' \
    -d '{"kind": "analysis"}'
```

The deployment, reverse proxy and configuration details are in
[`deploy/README.md`](../deploy/README.md).

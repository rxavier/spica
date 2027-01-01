# HTTP API

Routes are served by the picker process on the same port as the web UI (`:8030` by
default). Station streams and listener relays are described in [Streams](streams.md).

## Public routes

The listening page, stream relay, media and read-only client contracts are public:

| method | path | what |
|---|---|---|
| GET | `/health` | liveness, the station ids, whether analysis is on |
| GET | `/api/nowplaying`, `/api/nowplaying/{station}` | read-only AzuraCast-shaped now-playing |
| GET | `/s/{station}/streaminfo.json` | radio-browser stream-meta v2 station identity |
| GET | `/stations.m3u`, `/stations.xspf` | every station as a playlist |
| GET | `/{station}.m3u`, `/{station}.pls`, `/{station}.xspf` | one station as a playlist |
| GET | `/logo/{station}.png` | the station picture (uploaded, external, or the Spica mark with the station name) |

`/listen/*` and `/<station>.<ext>` are the audio; `/` and `/s/{station}` are the
listening page and its fragments.

## Operator API

Everything under `/admin/` requires the admin session cookie from `/admin/login`.
Unauthenticated API calls get a JSON `401`; console pages redirect to the login form
(GET) or return `401` (writes). On a fresh install there is no admin account yet:
`POST /admin/setup` with `setup_token`, `username`, `password` and `password_confirm`
creates the first one (once; after that it returns `409`). The one-time token is printed
by `docker compose logs init` (and stored in `state/setup-token`); setup removes it.
Sessions last 30 days and renew while in use.
The JSON operator API lives at `/admin/api/`:

| method | path | what |
|---|---|---|
| GET | `/admin/api/status` | every station: identity, on air, listeners, streams, timing, next, history, presence |
| POST | `/admin/api/pick/{station}` | force one pick, displacing what is waiting (on-air stations only) |
| POST | `/admin/api/skip/{station}` | cut the on-air track to the queued track, or queue a fresh picker choice if nothing is queued (on-air stations only) |
| POST | `/admin/api/directive/{station}` | set or clear the sticky pick directive (optional `"skip": true` cuts to its first pick; on-air stations only) |
| POST | `/admin/api/rebuild` | re-index the Subsonic library and rewrite the pools |
| POST | `/admin/api/liq` | regenerate the mixer script |
| POST | `/admin/api/enrich` | run one enrichment pass |
| GET | `/admin/api/genres`, `/admin/api/aliases` | the vocabulary and the operator's aliases |
| GET | `/admin/api/coverage` | genres, years, popularity, features and embeddings |
| GET/POST | `/admin/api/jobs` | the job list, or queue a kind |
| GET/PUT | `/admin/api/settings/subsonic` | Subsonic server connection (secrets are write-only) |
| POST | `/admin/api/settings/subsonic/test` | test a candidate connection without saving |
| GET/PUT | `/admin/api/settings/admin` | the admin username / change credentials |

`PUT /admin/api/settings/admin` takes JSON with `current_password`, `username` and
`new_password` (an empty `new_password` keeps the current password) and returns a fresh
session cookie.

`PUT /admin/api/settings/subsonic` takes JSON with `url`, `auth` (`api_key` or
`password`) and the matching `api_key` or `username`/`password`. The URL is any
Subsonic/OpenSubsonic server; API-key auth requires a server advertising the OpenSubsonic
`apiKeyAuthentication` extension (Navidrome 0.65+). Omitted fields keep the
current value; changing the auth method requires its credential. Saving tests the
connection, updates `state/settings.json`, re-indexes the library synchronously so every
stored stream URL uses the new connection, and returns the rebuild summary. Secrets are
never returned by `GET`. The same settings are editable at `/admin/settings` in the
console; the admin account can also be cleared from the CLI with
`docker compose run --rm picker spica admin reset`, which brings back the first-run
setup form (with a fresh setup token) and invalidates existing sessions.

`POST /admin/api/directive/{station}` takes JSON: `{"kind":"energy","direction":"up"}`,
`{"kind":"energy","direction":"down"}`, `{"kind":"style"}` or `{"kind":"clear"}`.
Add `"skip": true` to cut the current track to the directive's first pick in the same
action. Directives are relative to the track on air, apply to the next 4 picker picks,
and are cleared when the station has no listeners, stops its encoder, or falls back to
guarded rotation. Pick controls require the station to be on air; otherwise they return `422`. The same controls are on the station **Queue** tab; see
[Operator directives](picker-guards-and-penalties.md#operator-directives).

Job kinds for `POST /admin/api/jobs` include `refresh`, `musicbrainz`, `years`,
`popularity`, `analysis`, `loudness`, `reembed` and `retag`; for example:

```sh
curl -c cookies.txt -X POST http://localhost:8030/admin/login \
    -d 'username=your-admin-username&password=your-admin-password'
curl -b cookies.txt -X POST http://localhost:8030/admin/api/jobs \
    -H 'Content-Type: application/json' \
    -d '{"kind": "analysis"}'
```

`cookies.txt` is the cookie jar saved by signing in through `/admin/login`. The
deployment, reverse proxy and configuration details are in
[`deploy/README.md`](../deploy/README.md).

"""Optional enrichment: MusicBrainz ids, genres and popularity.

Names are the baseline — every library has them. IDs are a cache: each provider
fills what it can, and anything it cannot answer stays unresolved without
breaking a pick. Providers, cheapest first:

  1. Navidrome's own artist records — one call per artist, no search, no guessing
  2. MusicBrainz web service  — album MBID -> release -> artist MBID (1 req/s)
  3. ListenBrainz             — recording MBID -> listen counts (keyless)
  4. Last.fm                  — artist NAME -> tags (needs a key)

Nothing here is required: with no network and no key, the picker falls back to
search/filter over names.
"""

from __future__ import annotations

import json
import sqlite3
import time
import urllib.error
import urllib.parse
import urllib.request

from . import config, subsonic
from .queries import enrichment as enrich_queries

MB = "https://musicbrainz.org/ws/2"
LB = "https://labs.api.listenbrainz.org"
# A name search is a guess; below this score it is probably somebody else's record.
# The artist resolution and the year searches share the threshold.
NAME_MATCH_SCORE = 85
LF = "https://ws.audioscrobbler.com/2.0"

_last_call: dict[str, float] = {}


def _throttle(bucket: str, min_interval: float) -> None:
    now = time.time()
    wait = min_interval - (now - _last_call.get(bucket, 0.0))
    if wait > 0:
        time.sleep(wait)
    _last_call[bucket] = time.time()


# The rate limiters answer these while they recover; anything else is an answer.
_RETRYABLE = {429, 500, 502, 503, 504}


def _http_json(url: str, *, headers: dict | None = None, data: bytes | None = None,
               timeout: float = 20.0, attempts: int = 1):
    """One provider HTTP call: JSON out, retries only on transient failures.

    Retryable statuses and network errors wait 2s, then 6s, then give up with the
    last exception. Throttling stays with the caller, because each provider has its
    own rate.
    """
    last: Exception | None = None
    for attempt in range(attempts):
        request = urllib.request.Request(url, data=data, headers=headers or {})
        try:
            with urllib.request.urlopen(request, timeout=timeout) as response:
                return json.loads(response.read())
        except urllib.error.HTTPError as exc:
            last = exc
            if exc.code not in _RETRYABLE:
                raise
        except Exception as exc:  # timeout, DNS, reset
            last = exc
        if attempt + 1 < attempts:
            time.sleep(2 + attempt * 4)
    raise last if last is not None else RuntimeError("no provider response")


def _get_json(url: str, headers: dict | None = None, timeout: float = 20.0):
    return _http_json(url, headers=headers, timeout=timeout)


def _post_json(url: str, payload, headers: dict | None = None, timeout: float = 40.0):
    return _http_json(
        url,
        headers={"Content-Type": "application/json", **(headers or {})},
        data=json.dumps(payload).encode(),
        timeout=timeout,
    )


# ---------------------------------------------------------------- providers


def mb_release_artist(mbz_album_id: str) -> tuple[str | None, str | None]:
    """album MBID -> (artist MBID, artist name). One call per album, not per track."""
    if not mbz_album_id:
        return None, None
    _throttle("mb", 1.1)  # MusicBrainz asks for <= 1 req/s
    url = f"{MB}/release/{mbz_album_id}?inc=artist-credits&fmt=json"
    try:
        d = _mb_get(url)
        credits = d.get("artist-credit") or []
        for c in credits:
            artist = c.get("artist") or {}
            if artist.get("id"):
                return artist["id"], artist.get("name")
    except Exception:
        return None, None
    return None, None


def mb_recording_year(mbz_recording_id: str) -> int | None:
    """Earliest official release year for a recording.

    0 means MusicBrainz has no release date for it; None means the request failed,
    which must not be cached as a miss. One request per recording, throttled like
    the rest of MusicBrainz.
    """
    if not mbz_recording_id:
        return 0
    _throttle("mb", 1.1)
    url = f"{MB}/recording/{mbz_recording_id}?inc=releases&fmt=json"
    try:
        data = _mb_get(url)
    except Exception:  # noqa: BLE001 - a miss is cached as 0 and retried later
        return None
    years: list[tuple[int, str]] = []
    for release in data.get("releases") or []:
        date = str(release.get("date") or "")
        if len(date) >= 4 and date[:4].isdigit():
            years.append((int(date[:4]), str(release.get("status") or "")))
    if not years:
        return 0
    official = [year for year, status in years if status == "Official"]
    return min(official or [year for year, _ in years])


def _date_year(value: object) -> int:
    text = str(value or "")
    return int(text[:4]) if len(text) >= 4 and text[:4].isdigit() else 0


def _phrase(text: str) -> str:
    """One Lucene phrase, with the quoting the search parser expects."""
    return str(text or "").replace("\\", "\\\\").replace('"', '\\"')


def mb_release_year(release_mbid: str) -> tuple[str, int] | None:
    """(release-group id, first-release year) for a release.

    The release's own date is the edition we happen to own; a deluxe reissue says
    2011 for a 1997 record. The release group's first-release-date is the album's
    original year, which is the year the model's training data used. None is a
    failed request, ("", 0) a working request with no date.
    """
    if not release_mbid:
        return "", 0
    _throttle("mb", 1.1)
    try:
        data = _mb_get(f"{MB}/release/{release_mbid}?inc=release-groups&fmt=json")
    except Exception:  # noqa: BLE001 - a failure is retried, never cached
        return None
    group = data.get("release-group") or {}
    year = _date_year(group.get("first-release-date") or data.get("date"))
    return str(group.get("id") or ""), year


def mb_search_release_year(artist: str, album: str) -> tuple[str, int] | None:
    """Find a release by artist and album name, then take its group year.

    The name search is a guess, so only a strong hit (the artist resolution uses the
    same threshold) is allowed to become a year. A weak field is left alone rather
    than confidently wrong.
    """
    if not artist or not album:
        return "", 0
    _throttle("mb", 1.1)
    query = urllib.parse.urlencode({
        "query": f'release:"{_phrase(album)}" AND artist:"{_phrase(artist)}"',
        "fmt": "json", "limit": 5,
    })
    try:
        hits = _mb_get(f"{MB}/release?{query}").get("releases") or []
    except Exception:  # noqa: BLE001
        return None
    for hit in hits:
        if int(hit.get("score") or 0) >= NAME_MATCH_SCORE:
            return mb_release_year(str(hit.get("id") or ""))
    return "", 0


def mb_search_recording_year(artist: str, title: str) -> tuple[str, int] | None:
    """Find a recording by artist and title, then take its earliest release year."""
    if not artist or not title:
        return "", 0
    _throttle("mb", 1.1)
    query = urllib.parse.urlencode({
        "query": f'recording:"{_phrase(title)}" AND artist:"{_phrase(artist)}"',
        "fmt": "json", "limit": 5,
    })
    try:
        hits = _mb_get(f"{MB}/recording?{query}").get("recordings") or []
    except Exception:  # noqa: BLE001
        return None
    for hit in hits:
        if int(hit.get("score") or 0) >= NAME_MATCH_SCORE:
            mbid = str(hit.get("id") or "")
            year = mb_recording_year(mbid)
            return None if year is None else (mbid, year)
    return "", 0


def lfm_tags(name: str) -> list[str]:
    key = config.provider_settings()["lastfm_key"]
    if not key or not name:
        return []
    _throttle("lfm", 0.2)
    q = urllib.parse.urlencode(
        {"method": "artist.gettoptags", "artist": name, "autocorrect": 1,
         "api_key": key, "format": "json"}
    )
    try:
        d = _get_json(f"{LF}/?{q}")
        tags = d.get("toptags", {}).get("tag", [])
        return [t["name"] for t in tags if int(t.get("count", 0)) > 0][:15]
    except Exception:
        return []


# ------------------------------------------------------------------- store


def ensure_schema(conn: sqlite3.Connection) -> None:
    enrich_queries.ensure_schema(conn)


def cached_mbid(conn: sqlite3.Connection, name: str) -> str | None:
    return enrich_queries.cached_mbid(conn, name)


def remember_mbid(conn: sqlite3.Connection, name: str, mbid: str, source: str) -> None:
    with conn:
        enrich_queries.remember_mbid(conn, name, mbid, source, int(time.time()))


def navidrome_artist_mbid(artist_id: str) -> str:
    """The artist's MusicBrainz id straight out of Navidrome, or "".

    Most libraries already carry this: `getArtist` answers with a `musicBrainzId`,
    which is a name turned into an id by the thing that knows the answer rather
    than by a search.
    """
    if not artist_id:
        return ""
    try:
        return str(subsonic.get_artist(artist_id).get("musicBrainzId") or "")
    except Exception:
        return ""



def lb_popularity(mbids: list[str]) -> dict[str, dict]:
    """ListenBrainz listen counts for a batch of recordings, keyed by MBID.

    Batched, which is the whole point: 4,600 tracks cost about forty requests
    instead of 4,600, and the ids come from the library so nothing is fuzzy-matched.
    """
    if not mbids:
        return {}
    try:
        rows = _post_json(
            "https://api.listenbrainz.org/1/popularity/recording",
            {"recording_mbids": mbids},
        )
    except Exception:
        return {}
    return {
        row["recording_mbid"]: {
            "playcount": int(row.get("total_listen_count") or 0),
            "users": int(row.get("total_user_count") or 0),
            "source": "listenbrainz",
        }
        for row in rows
        if row.get("recording_mbid")
    }


def _mb_get(url: str, attempts: int = 3) -> dict:
    """One MusicBrainz GET, with patience: the limiter answers 503 under load and the
    call is otherwise fine a few seconds later."""
    return _http_json(
        url,
        headers={"User-Agent": config.provider_settings()["mb_user_agent"]},
        timeout=25,
        attempts=attempts,
    )


_ARTIST_IDS = "artist-mbids.json"


def _artist_overrides() -> dict[str, str]:
    """Operator pins: folded artist name -> MusicBrainz id.

    Name search is the weak link — 'Solaris' is a Hungarian prog band and also an
    ambient producer, 'Frost*' loses to Celtic Frost — so an operator can settle the
    question once, in $SPICA_CONFIG/artist-mbids.json.
    """
    from . import config

    try:
        from . import genres

        raw = json.loads((config.CONFIG_DIR / _ARTIST_IDS).read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {}
    return {genres.fold(k): str(v).strip() for k, v in raw.items() if v}


def _release_titles(mbid: str, attempts: int = 3) -> set[str]:
    """Album titles MusicBrainz credits to this artist. Empty on failure."""
    from . import genres

    for attempt in range(attempts):
        try:
            data = _mb_get(
                f"https://musicbrainz.org/ws/2/artist/{mbid}?inc=release-groups&limit=100&fmt=json"
            )
            return {genres.fold(g.get("title")) for g in data.get("release-groups", []) if g.get("title")}
        except Exception:
            time.sleep(1.5 * (attempt + 1))  # 429/503 from the rate limiter
    return set()


def mb_artist_genres(artist: str, albums: list[str] | None = None, pause=1.1,
                     mbid: str | None = None) -> dict | None:
    """MusicBrainz genres for an artist, most voted first.

    With `mbid` — the id Navidrome already carries for the artist — this is one lookup
    instead of a search. The search is where the failures came from: `blink‐182` is
    stored with a typographic hyphen and can never match `blink-182`, and a shared name
    the album titles cannot settle is answered "unknown" indefinitely. The id settles both,
    and costs half the requests.

    `None` means the question could not be asked — a timeout, a limiter that never
    recovered — and the caller should try again later. An empty `genres` list is an
    answer: MusicBrainz has nothing for this artist, and asking again today will not
    change it.

    Two calls for an unambiguous name: the search turns a name into an id, the lookup
    carries the genres with their vote counts. When several artists share the name, the
    candidates are checked against the album titles in the library and the one that
    actually owns those records wins; if none does, the answer is "unknown" rather than
    a confident wrong genre.
    """
    from . import config, genres

    if not artist:
        return None

    override = _artist_overrides().get(genres.fold(artist))
    name = artist
    if override:
        mbid = override
        time.sleep(pause)
    elif mbid:
        time.sleep(pause)
    else:
        query = urllib.parse.urlencode({"query": f'artist:"{artist}"', "fmt": "json", "limit": 5})
        try:
            hits = _mb_get(f"https://musicbrainz.org/ws/2/artist?{query}").get("artists") or []
        except Exception:
            return None
        hits = [h for h in hits if int(h.get("score") or 0) >= NAME_MATCH_SCORE][:5]
        if not hits:
            return {"mbid": "", "name": artist, "genres": []}
        chosen = hits[0]
        if len(hits) > 1 and albums:
            wanted = {genres.fold(a) for a in albums if a}
            best, best_overlap = None, 0
            for hit in hits:
                time.sleep(pause)
                overlap = len(wanted & _release_titles(hit["id"]))
                if overlap > best_overlap:
                    best, best_overlap = hit, overlap
            if best is None:
                return {"mbid": "", "name": artist, "genres": []}  # ambiguous, no opinion
            chosen = best
        elif len(hits) > 1:
            return {"mbid": "", "name": artist, "genres": []}  # shared name, no album titles
        mbid, name = chosen.get("id"), chosen.get("name") or artist
        time.sleep(pause)

    try:
        entity = _mb_get(f"https://musicbrainz.org/ws/2/artist/{mbid}?inc=genres+tags&fmt=json")
    except Exception:
        return None
    ranked = sorted(
        ({"name": g["name"], "votes": int(g.get("count") or 0)} for g in entity.get("genres", [])),
        key=lambda g: (-g["votes"], g["name"]),
    )
    return {"mbid": mbid, "name": name, "genres": ranked}


_VOCAB_FILE = "mb-genres.json"


def mb_genre_vocabulary(force: bool = False, pause: float = 1.0) -> set[str]:
    """MusicBrainz's own genre list — 2,200 names it considers genres.

    This is the difference between a tag and a genre: `psychedelic rock` and `stoner
    rock` are in it, `france`, `genius` and `cuatro puertorriqueno` are not. Cached for
    a month because it changes slowly and costs twenty-three throttled calls.
    """
    from . import config, genres

    path = config.STATE_DIR / _VOCAB_FILE
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
        if not force and time.time() - float(data.get("fetched_at") or 0) < 30 * 86400:
            return set(data.get("genres") or [])
    except (OSError, ValueError):
        pass

    names: list[str] = []
    offset = 0
    # No blanket except here: an outage must not look like an empty vocabulary, or
    # the caller imports every mood, nationality and file-manager artefact Last.fm
    # has for the artist.
    while True:
        page = _mb_get(
            f"https://musicbrainz.org/ws/2/genre/all?fmt=json&limit=100&offset={offset}"
        )
        batch = page.get("genres") or []
        if not batch:
            break
        names.extend(g["name"] for g in batch)
        offset += len(batch)
        if offset >= int(page.get("genre-count") or 0):
            break
        time.sleep(pause)
    if not names:
        raise RuntimeError("MusicBrainz returned an empty genre list")

    folded = sorted({genres.fold(n) for n in names if n})
    try:
        path.write_text(
            json.dumps({"fetched_at": int(time.time()), "genres": folded}), encoding="utf-8"
        )
    except OSError:
        pass
    return set(folded)

"""The station line-up browser: filters, rows and membership actions.

This is the read side of the station pane. Nothing here writes stations.json; the
browser edits an in-memory copy of the six line-up lists and the page's one Save
button persists them. That keeps a filter change cheap and lets "include all in this
view" mean the whole filtered result rather than the visible page.
"""

from __future__ import annotations

import json
import math
import sqlite3
import time

from starlette.datastructures import MultiDict

from .. import config, features, navidrome, popularity, rules
from .. import genres as genre_lib
from .. import tags as tag_store
from ..names import name_key
from ..queries import labels as label_queries
from ..queries import tags as tag_queries
from ..queries import tracks as track_queries

PAGE_SIZE = 50
VIEWS = ("tracks", "albums", "artists")
LEVEL = {"tracks": "tracks", "albums": "albums", "artists": "artists"}
KIND = {"track": "tracks", "album": "albums", "artist": "artists"}
STATUSES = ("all", "included", "partial", "excluded", "pinned", "blocked")

TAG_FIELDS = tag_store.RELIABLE_TARGETS
TAG_LABELS = {
    "valence": "Valence",
    "energy": "Energy",
    "danceability": "Dance",
    "instrumentalness": "Instr.",
    "acousticness": "Acoustic",
    "speechiness": "Speech",
    "loudness": "Loudness",
}
TAG_FORMAT = {name: ("float1" if name == "loudness" else "float2")
              for name in TAG_FIELDS}
TAG_UNIT = {"loudness": "dB"}

SET_FIELDS = (
    "include_artists", "exclude_artists",
    "include_albums", "exclude_albums",
    "include_tracks", "exclude_tracks",
)


def _raw_values(params, field: str) -> list[str]:
    """Every value of a form field, whether it arrived once or many times."""
    try:
        values = params.getlist(field) if hasattr(params, "getlist") else []
    except AttributeError:
        values = []
    if not values:
        value = params.get(field) if hasattr(params, "get") else None
        values = [] if value is None else [value]
    out: list[str] = []
    for value in values:
        if isinstance(value, (list, tuple)):
            out.extend(str(item).strip() for item in value if str(item).strip())
            continue
        text = str(value or "").strip()
        if not text:
            continue
        try:
            parsed = json.loads(text)
        except (TypeError, ValueError):
            out.extend(line.strip() for line in text.splitlines() if line.strip())
            continue
        if isinstance(parsed, str):
            out.extend(line.strip() for line in parsed.splitlines() if line.strip())
        elif isinstance(parsed, list):
            out.extend(str(item).strip() for item in parsed if str(item).strip())
        else:
            # A bare name such as "123" is valid JSON but is still one value.
            out.append(text)
    return out


def _get_list(params, field: str) -> list[str]:
    try:
        values = params.getlist(field) if hasattr(params, "getlist") else []
    except AttributeError:
        values = []
    if values:
        return [str(value) for value in values]
    value = params.get(field) if hasattr(params, "get") else None
    if value is None:
        return []
    if isinstance(value, (list, tuple)):
        return [str(item) for item in value]
    return [str(value)]


def _dedupe(values, *, names: bool = False) -> list[str]:
    seen: set[str] = set()
    out: list[str] = []
    for value in values:
        key = name_key(value) if names else str(value)
        if key and key not in seen:
            seen.add(key)
            out.append(str(value))
    return out


def _disjoint(include: list[str], exclude: list[str], *, names: bool = False):
    """An entity is in one list or the other, never both. Exclude wins."""
    if names:
        blocked = {name_key(value) for value in exclude}
        include = [value for value in include if name_key(value) not in blocked]
    else:
        blocked = set(exclude)
        include = [value for value in include if value not in blocked]
    return include, exclude


def parse_sets(params) -> dict[str, list[str]]:
    sets = {
        "include_artists": _dedupe(_raw_values(params, "include_artists"), names=True),
        "exclude_artists": _dedupe(_raw_values(params, "exclude_artists"), names=True),
        "include_albums": _dedupe(_raw_values(params, "include_albums")),
        "exclude_albums": _dedupe(_raw_values(params, "exclude_albums")),
        "include_tracks": _dedupe(_raw_values(params, "include_tracks")),
        "exclude_tracks": _dedupe(_raw_values(params, "exclude_tracks")),
    }
    for level in ("artists", "albums", "tracks"):
        inc, exc = _disjoint(
            sets[f"include_{level}"], sets[f"exclude_{level}"],
            names=(level == "artists"))
        sets[f"include_{level}"], sets[f"exclude_{level}"] = inc, exc
    return sets


def item_with_sets(item: dict, sets: dict[str, list[str]]) -> dict:
    out = dict(item)
    out.update({field: list(sets.get(field, [])) for field in SET_FIELDS})
    return out


CUT_FIELDS = (
    ("year_min", "year_from", int),
    ("year_max", "year_to", int),
    ("duration_min", "min_duration", int),
    ("duration_max", "max_duration", int),
    ("pop_min", "min_popularity", int),
    ("pop_max", "max_popularity", int),
)


def item_with_cuts(item: dict, params) -> dict:
    """The station as the form's range controls currently define it.

    The ranges are the station's hard cuts, so the table's play state has to see
    the draft values, not only the saved ones. Called on the page (with the saved
    cuts seeded in) and on every table request (with the form's values).
    """
    out = dict(item)
    for form_key, field, cast in CUT_FIELDS:
        value = params.get(form_key) if hasattr(params, "get") else None
        if value in (None, ""):
            continue
        try:
            out[field] = cast(float(value))
        except (TypeError, ValueError):
            continue
    return out


def seed_saved_cuts(item: dict, params) -> MultiDict:
    """The page's initial controls: saved cuts fill keys the URL did not set."""
    data = MultiDict(params)
    for form_key, field, _cast in CUT_FIELDS:
        value = item.get(field)
        if value is not None and not data.get(form_key):
            data[form_key] = str(value)
    return data


def _rule_text(sets: dict[str, list[str]], prefix: str) -> str:
    parts = []
    for level, word in (("artists", "artist"), ("albums", "album"), ("tracks", "track")):
        count = len(sets.get(f"{prefix}_{level}", []))
        if count:
            parts.append(f"{count} {word}{'' if count == 1 else 's'}")
    return " · ".join(parts)


def lineup_summary(sets: dict[str, list[str]]) -> dict:
    has_includes = any(sets.get(f"include_{level}") for level in LEVEL)
    return {
        **{field: sets.get(field, []) for field in SET_FIELDS},
        "has_includes": has_includes,
        "include_count": sum(len(sets.get(f"include_{level}", [])) for level in LEVEL),
        "exclude_count": sum(len(sets.get(f"exclude_{level}", [])) for level in LEVEL),
        "include_text": _rule_text(sets, "include"),
        "exclude_text": _rule_text(sets, "exclude"),
    }


def _set_many(sets: dict[str, list[str]], kind: str, keys,
              action: str) -> None:
    level = KIND.get(kind)
    keys = [str(key) for key in keys if str(key).strip()]
    if not level or not keys or action not in ("include", "exclude", "clear"):
        return
    inc = list(sets.get(f"include_{level}", []))
    exc = list(sets.get(f"exclude_{level}", []))
    if level == "artists":
        wanted = {name_key(key) for key in keys}
        inc = [value for value in inc if name_key(value) not in wanted]
        exc = [value for value in exc if name_key(value) not in wanted]
    else:
        wanted = set(keys)
        inc = [value for value in inc if value not in wanted]
        exc = [value for value in exc if value not in wanted]
    if action == "include":
        inc.extend(keys)
    elif action == "exclude":
        exc.extend(keys)
    sets[f"include_{level}"] = inc
    sets[f"exclude_{level}"] = exc


def _set_one(sets: dict[str, list[str]], kind: str, key: str, action: str) -> None:
    _set_many(sets, kind, [key], action)


def _to_float(value, default: float) -> float:
    try:
        return float(value)
    except (TypeError, ValueError):
        return default


def _to_int(value, default: int = 1) -> int:
    try:
        return int(float(value))
    except (TypeError, ValueError):
        return default


def _clamp(value: float, low: float, high: float) -> float:
    return min(high, max(low, value))


def _fmt(value: float | None, kind: str) -> str:
    if value is None:
        return ""
    if kind == "int":
        return str(int(round(value)))
    if kind == "float1":
        return f"{value:.1f}"
    if kind == "float2":
        return f"{value:.2f}"
    if kind == "percent":
        return f"{int(round(value))}%"
    if kind == "duration":
        seconds = max(0, int(round(value)))
        return f"{seconds // 60}:{seconds % 60:02d}"
    return str(value)


def _range(params, key: str, label: str, low: float, high: float, *,
           step: float, fmt: str, unit: str = "", enabled: bool = True) -> dict:
    lo = _clamp(_to_float(params.get(f"{key}_min"), low), low, high)
    hi = _clamp(_to_float(params.get(f"{key}_max"), high), low, high)
    if lo > hi:
        lo, hi = hi, lo
    active = enabled and (lo > low or hi < high)
    return {
        "key": key,
        "label": label,
        "min": low,
        "max": high,
        "lo": lo,
        "hi": hi,
        "step": step,
        "format": fmt,
        "unit": unit,
        "enabled": enabled,
        "active": active,
        "lo_text": _fmt(lo, fmt),
        "hi_text": _fmt(hi, fmt),
    }


def _genre_words(conn: sqlite3.Connection, selected: list[str]) -> set[str]:
    """The stored labels behind the operator's chosen rollups, folded for compare."""
    if not selected:
        return set()
    members = label_queries.members_by_rollup(conn)
    out: set[str] = set()
    for name in selected:
        for label in label_queries.member_labels(conn, name, members) or [name]:
            out.add(genre_lib.fold(genre_lib.canonical(label)))
    return out


_INDEX_CACHE: tuple[tuple[str, int], float, dict, dict, list[dict]] | None = None


def _index_maps(conn: sqlite3.Connection) -> tuple[dict, dict, list[dict]]:
    """Labels, popularity profiles and genre options, cached for a few seconds."""
    global _INDEX_CACHE
    path = config.STATE_DIR / "index.db"
    try:
        key = (str(path), path.stat().st_mtime_ns)
    except OSError:
        key = None
    now = time.monotonic()
    if _INDEX_CACHE is not None and key is not None and _INDEX_CACHE[0] == key and now - _INDEX_CACHE[1] < 5:
        return _INDEX_CACHE[2], _INDEX_CACHE[3], _INDEX_CACHE[4]
    labels = navidrome.labels_by_track(conn)
    pops = popularity.profiles(conn)
    options = [
        {"label": row["label"], "tracks": row["tracks"]}
        for row in label_queries.genre_counts(conn)
    ]
    if key is not None:
        _INDEX_CACHE = (key, now, labels, pops, options)
    return labels, pops, options


def _tag_maps() -> dict[str, object]:
    """The current tagger's rows, shared with the picker's own cache."""
    return tag_store.current_map()


def _tag_values(vector) -> dict[str, float] | None:
    if vector is None:
        return None
    return {name: float(vector[tag_store.TARGET[name]]) for name in TAG_FIELDS}


def _track_row(row: sqlite3.Row, lineup: rules.Lineup, labels, tags, pops) -> dict:
    track_id = str(row["id"])
    artist = str((row["album_artist"] or row["artist"] or "?").strip())
    album = str(row["album"] or "?").strip()
    album_id = str(row["album_id"] or "")
    album_key = album_id or f"{name_key(artist)}::{name_key(album)}"
    state = lineup.state(row)
    plays = lineup.plays(row)
    tag_values = _tag_values(tags.get(track_id))
    track_labels = list(labels.get(track_id, ()))
    return {
        "kind": "track",
        "key": track_id,
        "id": track_id,
        "title": str(row["title"] or "?"),
        "artist": artist,
        "artist_key": name_key(artist),
        "album": album,
        "album_id": album_id,
        "album_key": album_key,
        "track_no": int(row["track_no"] or 0),
        "year": int(row["year"] or 0),
        "duration": int(row["duration"] or 0),
        "genres": track_labels,
        "genre_forms": {
            genre_lib.fold(genre_lib.canonical(label)) for label in track_labels
        },
        "tag_values": tag_values,
        "pop": pops.get(track_id),
        "state": state,
        "plays": plays,
        "direct": ("included" if state > 0
                   else "excluded" if state < 0 else ""),
    }


def _mean(values) -> float | None:
    values = [value for value in values if value is not None]
    return sum(values) / len(values) if values else None


def _group_rows(tracks: list[dict], view: str, sets: dict[str, list[str]]) -> list[dict]:
    if view == "tracks":
        return tracks
    groups: dict[str, dict] = {}
    for track in tracks:
        key = track["album_key"] if view == "albums" else track["artist_key"]
        group = groups.get(key)
        if group is None:
            group = groups[key] = {
                "kind": "album" if view == "albums" else "artist",
                "key": key,
                "tracks": [],
                "albums": set(),
                "year_lo": 0,
                "year_hi": 0,
            }
        group["tracks"].append(track)
        if track["album_key"]:
            group["albums"].add(track["album_key"])
        if track["year"]:
            lo = group["year_lo"]
            hi = group["year_hi"]
            group["year_lo"] = track["year"] if not lo else min(lo, track["year"])
            group["year_hi"] = track["year"] if not hi else max(hi, track["year"])

    include_artists = {name_key(value) for value in sets["include_artists"]}
    exclude_artists = {name_key(value) for value in sets["exclude_artists"]}
    include_albums = set(sets["include_albums"])
    exclude_albums = set(sets["exclude_albums"])

    for key, group in groups.items():
        tracks = group["tracks"]
        first = tracks[0]
        playing = sum(1 for track in tracks if track["plays"])
        total = len(tracks)
        if view == "albums":
            group["name"] = first["album"]
            group["artist"] = first["artist"]
            group["album"] = first["album"]
            group["album_id"] = first["album_id"]
            group["year"] = next((t["year"] for t in tracks if t["year"]), 0)
            group["action_key"] = first["album_id"] or key
            group["direct"] = (
                "included" if key in include_albums
                else "excluded" if key in exclude_albums else "")
        else:
            group["name"] = first["artist"]
            group["artist"] = first["artist"]
            group["action_key"] = first["artist"]
            group["year"] = group["year_lo"]
            group["direct"] = (
                "included" if first["artist_key"] in include_artists
                else "excluded" if first["artist_key"] in exclude_artists else "")
        group["playing"] = playing
        group["total"] = total
        group["plays"] = bool(total) and playing == total
        group["status"] = (
            "playing" if playing == total and total
            else "partial" if playing else "not")
        group["genres"] = sorted({label for track in tracks for label in track["genres"]})
        group["genre_forms"] = set().union(
            *(track["genre_forms"] for track in tracks)) if tracks else set()
        group["tag_values"] = {
            name: _mean(track["tag_values"].get(name)
                        if track["tag_values"] else None for track in tracks)
            for name in TAG_FIELDS
        }
        group["pop"] = _mean(track["pop"] for track in tracks)
        group["duration"] = _mean(track["duration"] for track in tracks if track["duration"])
        group["search"] = name_key(
            f"{group['artist']} {group['name']}" if view == "albums"
            else group["name"])
        group["year_lo"] = group["year_lo"] or 0
        group["year_hi"] = group["year_hi"] or 0
    return list(groups.values())


def _tag_cells(row: dict, tag_bounds: dict[str, tuple[float, float]]) -> list[dict]:
    cells = []
    for name in TAG_FIELDS:
        value = (row.get("tag_values") or {}).get(name)
        low, high = tag_bounds[name]
        pct = 0.0
        if value is not None and high > low:
            pct = (value - low) / (high - low) * 100
        cells.append({
            "key": name,
            "value": value,
            "text": _fmt(value, TAG_FORMAT[name]),
            "pct": max(0.0, min(100.0, pct)),
        })
    return cells


def _matches_year(row: dict, view: str, rng: dict | None) -> bool:
    if rng is None:
        return True
    lo, hi = rng["lo"], rng["hi"]
    if view == "albums":
        return bool(row["year"]) and lo <= row["year"] <= hi
    if view == "artists":
        return bool(row["year_hi"]) and row["year_hi"] >= lo and row["year_lo"] <= hi
    return bool(row["year"]) and lo <= row["year"] <= hi


def _matches_range(value, rng: dict | None) -> bool:
    if rng is None:
        return True
    return value is not None and rng["lo"] <= value <= rng["hi"]


def _status_ok(row: dict, status: str, view: str) -> bool:
    if status == "all":
        return True
    if status == "pinned":
        return row["direct"] == "included"
    if status == "blocked":
        return row["direct"] == "excluded"
    if status == "included":
        return (row["plays"] if view == "tracks"
                else row["status"] in ("playing", "partial"))
    if status == "partial":
        return row["status"] == "partial"
    if status == "excluded":
        return not row["plays"] if view == "tracks" else row["status"] == "not"
    return True


def _sort_key(row: dict, key: str, view: str):
    if key in TAG_FIELDS:
        value = (row.get("tag_values") or {}).get(key)
        # Missing tags sort last in both directions, not first on a descending sort.
        return -1e9 if value is None else value
    if key == "state":
        return (0 if row["plays"] else 1, row.get("name") or row.get("title") or "")
    if key == "artist":
        return name_key(row.get("artist") or "")
    if key == "album":
        return name_key(row.get("album") or row.get("name") or "")
    if key == "name":
        return name_key(row.get("name") or "")
    if key in ("year", "year_lo"):
        return row.get("year_lo" if key == "year_lo" else "year") or 0
    if key == "duration":
        return row.get("duration") or 0
    if key == "tracks":
        return row.get("total") or 0
    if key == "albums":
        return len(row.get("albums") or ())
    if key == "playing":
        return row.get("playing") or 0
    if key == "title":
        return name_key(row.get("title") or "")
    return name_key(row.get("name") or row.get("title") or "")


def build(conn: sqlite3.Connection, item: dict, params,
          sets: dict[str, list[str]] | None = None) -> dict:
    """Everything the filter bar and the current table need."""
    sets = sets if sets is not None else parse_sets(params)
    view = str(params.get("view") or "tracks").lower()
    if view not in VIEWS:
        view = "tracks"
    q = str(params.get("q") or "").strip()[:80]
    genres = _dedupe(_get_list(params, "genre"))
    status = str(params.get("status") or "all").lower()
    if status not in STATUSES:
        status = "all"

    labels, pops, genre_options = _index_maps(conn)
    tags = _tag_maps()
    item = item_with_cuts(item_with_sets(item, sets), params)
    station = config.station_from_dict(item)
    lineup = rules.Lineup(station, pops=pops)

    raw = track_queries.library_rows(conn)
    usable = [row for row in raw if rules.usable(row)]
    tracks = [_track_row(row, lineup, labels, tags, pops) for row in usable]

    playing_tracks = [track for track in tracks if track["plays"]]
    years = [track["year"] for track in playing_tracks if track["year"]]
    draft_stats = {
        "tracks": len(playing_tracks),
        "artists": len({track["artist_key"] for track in playing_tracks}),
        "albums": len({track["album_key"] for track in playing_tracks}),
        "year_from": min(years) if years else 0,
        "year_to": max(years) if years else 0,
    }

    # Rules that point at something the library no longer has are kept (a rename
    # or a moved file should not silently rewrite the station), but they need to
    # be visible and removable or the operator can be stuck in an empty line-up.
    track_ids = {row["id"] for row in usable}
    album_ids = {str(row["album_id"]) for row in usable if row["album_id"]}
    artist_keys = {
        name_key(str(row["album_artist"] or row["artist"] or "")) for row in usable
    }
    stale_rules: list[dict] = []
    for kind, level, known in (
        ("artist", "artists", artist_keys),
        ("album", "albums", album_ids),
        ("track", "tracks", track_ids),
    ):
        for field in (f"include_{level}", f"exclude_{level}"):
            for value in sets.get(field, []):
                key = name_key(value) if kind == "artist" else str(value)
                if key not in known:
                    stale_rules.append({"kind": kind, "key": value})

    # Bounds come from the playable library, so a filter's full range is the
    # library's own range and "full range" is unambiguously inactive.
    years = [row["year"] for row in tracks if row["year"]]
    year_bounds = (min(years), max(years)) if years else (0, 0)
    durations = [row["duration"] for row in tracks if row["duration"]]
    duration_bounds = (0, max(durations)) if durations else (0, 0)
    tagged_ids = {row["id"] for row in tracks if row["id"] in tags}
    tag_bounds: dict[str, tuple[float, float]] = {}
    for name in TAG_FIELDS:
        if name == "loudness":
            values = [float(tags[row_id][tag_store.TARGET[name]])
                      for row_id in tagged_ids if tags.get(row_id) is not None]
            if values:
                low, high = float(min(values)), float(max(values))
                if high <= low:
                    high = low + 1.0
                tag_bounds[name] = (math.floor(low * 10) / 10, math.ceil(high * 10) / 10)
            else:
                tag_bounds[name] = (-40.0, 0.0)
        else:
            tag_bounds[name] = (0.0, 1.0)

    year_filter = _range(params, "year", "Year", year_bounds[0], year_bounds[1],
                         step=1, fmt="int", enabled=bool(years))
    duration_filter = _range(params, "duration", "Length", duration_bounds[0],
                             duration_bounds[1], step=1, fmt="duration",
                             enabled=bool(durations))
    pop_filter = _range(params, "pop", "Popularity", 0.0, 100.0, step=1,
                        fmt="percent", enabled=bool(pops))
    tag_filters = [
        _range(params, name, TAG_LABELS[name], *tag_bounds[name],
               step=0.1 if name == "loudness" else 0.01,
               fmt=TAG_FORMAT[name], unit=TAG_UNIT.get(name, ""),
               enabled=bool(tagged_ids))
        for name in TAG_FIELDS
    ]
    active_filters: list[dict] = []
    if q:
        active_filters.append({"key": "q", "label": "search", "value": q})
    if genres:
        active_filters.append({"key": "genre", "label": "genre", "value": ", ".join(genres)})
    for flt in (year_filter, duration_filter, pop_filter, *tag_filters):
        if flt["active"]:
            active_filters.append({
                "key": flt["key"],
                "label": flt["label"].lower(),
                "value": f"{flt['lo_text']}–{flt['hi_text']}"
                         + (f" {flt['unit']}" if flt["unit"] else ""),
            })
    if status != "all":
        active_filters.append({"key": "status", "label": "status", "value": status})

    # The panel holds genre and tag ranges only; the year/length/popularity cuts
    # live outside it. Its badge and open state should describe what is inside.
    panel_count = (1 if genres else 0) + sum(1 for flt in tag_filters if flt["active"])

    wanted_genres = _genre_words(conn, genres)

    def keep(row: dict) -> bool:
        if q and name_key(q) not in row.get("search", ""):
            return False
        if wanted_genres and not (row.get("genre_forms") & wanted_genres):
            return False
        if not _matches_year(row, view, year_filter if year_filter["active"] else None):
            return False
        if not _matches_range(row.get("duration") or None,
                              duration_filter if duration_filter["active"] else None):
            return False
        if not _matches_range(row.get("pop"),
                              pop_filter if pop_filter["active"] else None):
            return False
        for flt in tag_filters:
            if not flt["active"]:
                continue
            value = (row.get("tag_values") or {}).get(flt["key"])
            if value is None or not (flt["lo"] <= value <= flt["hi"]):
                return False
        return True

    for row in tracks:
        row["search"] = name_key(
            f"{row['artist']} {row['album']} {row['title']}")
        row["name"] = row["title"]

    grouped = _group_rows(tracks, view, sets)
    filtered = [row for row in grouped if keep(row)]

    status_counts = {
        "all": len(filtered),
        "included": sum(1 for row in filtered
                        if (row["plays"] if view == "tracks"
                            else row["status"] in ("playing", "partial"))),
        "partial": sum(1 for row in filtered
                       if view != "tracks" and row["status"] == "partial"),
        "excluded": sum(1 for row in filtered
                        if (not row["plays"] if view == "tracks"
                            else row["status"] == "not")),
        "pinned": sum(1 for row in filtered if row["direct"] == "included"),
        "blocked": sum(1 for row in filtered if row["direct"] == "excluded"),
    }
    filtered = [row for row in filtered if _status_ok(row, status, view)]

    default_sort = {"tracks": "artist", "albums": "artist", "artists": "name"}[view]
    sort = str(params.get("sort") or default_sort).lower()
    allowed = {"artist", "album", "title", "name", "year", "year_lo",
               "duration", "tracks", "albums", "playing", "state", *TAG_FIELDS}
    if sort not in allowed:
        sort = default_sort
    direction = str(params.get("dir") or "asc").lower()
    if direction not in ("asc", "desc"):
        direction = "asc"
    filtered.sort(key=lambda row: _sort_key(row, sort, view),
                  reverse=(direction == "desc"))

    total = len(filtered)
    pages = max(1, math.ceil(total / PAGE_SIZE))
    page = min(max(1, _to_int(params.get("page"), 1)), pages)
    start = (page - 1) * PAGE_SIZE
    rows = filtered[start:start + PAGE_SIZE]
    for row in rows:
        row["tag_cells"] = _tag_cells(row, tag_bounds)
        row["genre_text"] = " · ".join(row.get("genres", ())[:4])

    tag_coverage = {
        "tagged": len(tagged_ids),
        "total": len(tracks),
        "percent": round(len(tagged_ids) * 100 / len(tracks), 1) if tracks else 0.0,
        "enabled": bool(tagged_ids),
    }
    return {
        "view": view,
        "rows": rows,
        "draft_stats": draft_stats,
        # Pre-pagination rows, the scope of a bulk include/exclude. Not sent to
        # the template on normal renders; the action handler uses it.
        "matching_rows": filtered,
        "page": page,
        "pages": pages,
        "total": total,
        "status_counts": status_counts,
        "status": status,
        "q": q,
        "genres": genres,
        "genre_options": genre_options,
        "tag_columns": [
            {"key": name, "label": TAG_LABELS[name], "unit": TAG_UNIT.get(name, "")}
            for name in TAG_FIELDS
        ],
        "tag_bounds": tag_bounds,
        "tag_coverage": tag_coverage,
        "stale_rules": stale_rules,
        "year_filter": year_filter,
        "duration_filter": duration_filter,
        "pop_filter": pop_filter,
        "tag_filters": tag_filters,
        "active_filters": active_filters,
        "panel_count": panel_count,
        "panel_open": bool(panel_count),
        "sort": sort,
        "dir": direction,
        "sets": sets,
    }


def apply_action(conn: sqlite3.Connection, item: dict, params) -> dict:
    """Apply one row/bulk action to a copy of the line-up; never writes it."""
    sets = parse_sets(params)
    action = str(params.get("action") or "").lower()
    kind = str(params.get("kind") or "").lower()
    key = str(params.get("key") or "")
    if action in ("include", "exclude", "clear") and key:
        _set_one(sets, kind, key, action)
    elif action == "clear_all":
        for field in SET_FIELDS:
            sets[field] = []
    elif action in ("include_all", "exclude_all"):
        view = str(params.get("view") or "tracks").lower()
        if view in VIEWS:
            kind = {"tracks": "track", "albums": "album", "artists": "artist"}[view]
            context = build(conn, item_with_sets(item, sets), params, sets=sets)
            keys = [row.get("action_key") or row["key"]
                    for row in context["matching_rows"]]
            _set_many(sets, kind, keys,
                      "include" if action == "include_all" else "exclude")
    return item_with_sets(item, sets)

"""What a station's rules select.

The predicate is shared by the picker, the fallback rotation, the console preview and
the API: a track that does not match here cannot play anywhere on that station.
"""

from __future__ import annotations

import sqlite3

from . import config, genres as genre_lib, navidrome, popularity
from .queries import tracks as track_queries


def station_matcher(conn: sqlite3.Connection, st: config.Station, by_track=None):
    """One predicate that decides whether a track may play on this station.

    Used by the pool builder AND by the picker's tools, so a station's rules are a
    constraint on what the model can return, not a suggestion in its prompt.

    ``by_track`` lets a caller that already holds the label map pass it in; the
    picker caches that map, so rebuilding it here would undo the cache.
    """
    by_track = by_track if by_track is not None else navidrome.labels_by_track(conn)
    # A station picks labels from the vocabulary, so this is set membership: no
    # substring guessing about what a genre name might have meant.
    #
    # The operator's aliases are a station-selection rollup, and they act HERE, at
    # match time: a track stored under its fine label ("Nu Disco") also answers the
    # rollup the operator filed it under ("Electronic"). Only the *track* side is rolled
    # up — the station's own words keep their spelling (builtin spelling fixes aside),
    # so a station that ticks "Nu Disco" is asking for nu disco and not for the whole
    # Electronic rollup.
    canon: dict[str, str] = {}
    for track_labels in by_track.values():
        for label in track_labels:
            if label not in canon:
                canon[label] = genre_lib.fold(genre_lib.canonical(label))

    def forms(labels) -> set[str]:
        out = set()
        for label in labels:
            out.add(genre_lib.fold(label))
            out.add(canon.get(label) or genre_lib.fold(genre_lib.canonical(label)))
        return out

    include = {genre_lib.fold(genre_lib.canonical(g, operator=False)) for g in st.genres if genre_lib.fold(g)}
    exclude = {genre_lib.fold(genre_lib.canonical(g, operator=False)) for g in st.exclude_genres if genre_lib.fold(g)}
    wanted = {a.strip().casefold() for a in st.artists if a.strip()}
    unwanted = {a.strip().casefold() for a in st.exclude_artists if a.strip()}

    def ok(row: sqlite3.Row) -> bool:
        if not row["uri"]:
            return False
        keys = row.keys()
        # A four-second gap between songs is a track to the index, not a track to a
        # station: it airs as dead air, and the fallback rotation played one fifty-two
        # times. Unknown duration is left alone — no data is not a veto.
        if "duration" in keys:
            duration = int(row["duration"] or 0)
            if config.MIN_TRACK_S and duration and duration < config.MIN_TRACK_S:
                return False
            if st.min_duration and duration and duration < st.min_duration:
                return False
            if st.max_duration and duration and duration > st.max_duration:
                return False
        year = row["year"] or 0
        if st.year_from and year and year < st.year_from:
            return False
        if st.year_to and year and year > st.year_to:
            return False
        # Both names count as "this artist": a station that includes the act should
        # catch its tracks with guests, and one that excludes it should not let them
        # in through the credit.
        record_artist = (row["album_artist"] if "album_artist" in keys else "") or ""
        names = {(row["artist"] or "").casefold(), record_artist.casefold()} - {""}
        # An excluded artist is the most specific rule there is, so it wins outright.
        if unwanted and names & unwanted:
            return False
        # Genres and artists are both ways *in*: a track plays if it matches a
        # ticked genre OR belongs to a named artist. An artist list therefore
        # reaches outside the genres rather than narrowing them.
        by_artist = bool(wanted) and bool(names & wanted)
        labels = forms(by_track.get(row["id"], ())) if (include or wanted or exclude) else set()
        if include or wanted:
            by_genre = bool(include) and bool(labels & include)
            if not (by_genre or by_artist):
                return False
        # And a named artist is an exception the other way too: naming it is the
        # deliberate act, so it plays even when its genre is vetoed. A station that
        # excludes Progressive Rock and lists Giraffe wants Giraffe.
        if exclude and not by_artist:
            if labels & exclude:
                return False
        return True

    return ok


def station_match(conn: sqlite3.Connection, st: config.Station,
                  matcher=None) -> tuple[list[sqlite3.Row], bool]:
    """The station's playable rows, and whether its rules matched nothing.

    `True` means the rows are the whole library because the rules were empty or a
    typo: callers that ask "may this track play?" have to allow anything, the same
    way the pool and the tools do.
    """
    from .queries import tracks as track_queries

    rows = track_queries.playable_tracks(conn)
    ok = matcher if matcher is not None else station_matcher(conn, st)
    picked = [r for r in rows if ok(r)]
    if picked:
        from . import popularity

        # The relative-popularity band is a refinement, not a rule: when it would
        # empty an otherwise valid station it is ignored rather than falling back
        # to the whole library.
        return popularity.filter_rows(conn, picked, st), False

    # A station whose rules match nothing must never go on air empty: say so
    # loudly and fall back to the whole library. This is what a typo, or a
    # library with no genre tags at all, looks like.
    print(
        f"WARNING station {st.id}: rules (genres {list(st.genres)}) match no tracks "
        f"({len(rows)} candidates) — falling back to the whole library",
        flush=True,
    )
    return rows, True


def rows_for_station(conn: sqlite3.Connection, st: config.Station, matcher=None) -> list[sqlite3.Row]:
    return station_match(conn, st, matcher)[0]



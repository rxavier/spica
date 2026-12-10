"""The live exclusion set: what may not air again right now.

Counts picks, the track on air, and everything queued; the fallback rotation is
transport between picks, not guard history. The windows only relax when the guards
leave nothing to play; the on-air and queued exclusions never do.
"""

from __future__ import annotations

from dataclasses import dataclass

from .. import mixer, navidrome, queue

# The largest window the station-shape formula can produce. The picker passes its
# own need; this default keeps a direct caller from reading too short a tail.
READ_PICKS = 80


def is_pick(entry) -> bool:
    """Whether a play-ledger line came from the picker.

    `dj` is the source `plays` gives a track that is in the pick log; a missing
    source is a simulation's synthetic history, where every entry is a pick.
    """
    return str(entry.get("source") or "") in ("", "dj")


@dataclass(frozen=True)
class Recent:
    """The play ledger slice and the queued picks, read once per pick."""

    plays: tuple[dict, ...]
    queued: tuple[str, ...]

    @property
    def picks(self) -> tuple[dict, ...]:
        return tuple(entry for entry in self.plays if is_pick(entry))


def _read_plays(station, need: int) -> tuple[dict, ...]:
    """The play tail, grown until it holds `need` picks or the ledger runs out.

    The ledger is trimmed to a bounded tail, so "the ledger runs out" is a real
    stopping point rather than a promise to scan years of rotation.
    """
    want = max(1, need)
    grab = max(want * 2, 64)
    while True:
        plays = tuple(queue.recent(station, grab))
        if sum(1 for entry in plays if is_pick(entry)) >= want:
            return plays
        if len(plays) < grab:
            return plays
        grab *= 2


def read_recent(station, *, history=None, queued=None, need: int = READ_PICKS) -> Recent:
    """One ledger slice for the guards, the context and the penalties.

    ``history`` and ``queued`` override the live state for a simulation; a simulated
    history is already everything the caller wants considered, so it is not grown.
    """
    if history is not None:
        plays = tuple(history)
    else:
        plays = _read_plays(station, need)
    ahead = tuple(live_queued(station) if queued is None else [str(q) for q in queued])
    return Recent(plays, ahead)


@dataclass(frozen=True)
class Guards:
    ids: frozenset[str]
    artists: frozenset[str]
    albums: frozenset[str]

    def allows(self, row) -> bool:
        if row["id"] in self.ids:
            return False
        key = navidrome.name_key(row["album_artist"] or row["artist"])
        if key and key in self.artists:
            return False
        if self.albums and row["album_id"] and row["album_id"] in self.albums:
            return False
        return True


def live_queued(station) -> list[str]:
    try:
        return list(mixer.queued_ids(station))
    except Exception:  # noqa: BLE001 - Liquidsoap down: the rest still applies
        return []


def guards(lib, station, *, track_picks: int | None = None,
           artist_picks: int | None = None, albums: bool = True,
           recent: Recent | None = None, history: list | None = None,
           queued: list | None = None) -> Guards:
    """Build the exclusion set from the live queue and the picks in the play ledger.

    ``recent`` is the one ledger slice the picker already read; ``history`` and
    ``queued`` override the live state for a simulation. ``track_picks`` and
    ``artist_picks`` are the ladder's relaxation knobs; zero means "current track
    only", never "nothing on air". When either is None it comes from the station's
    own shape, so a small station is not starved and a large one is not under-guarded.
    """
    if track_picks is None or artist_picks is None:
        station_shape = lib.caches.station_shape(station)
        if track_picks is None:
            track_picks = station_shape.track_window
        if artist_picks is None:
            artist_picks = station_shape.artist_window
    if recent is None:
        recent = read_recent(station, history=history, queued=queued,
                             need=max(track_picks, artist_picks, 1))
    plays = list(recent.plays)
    queued = list(recent.queued)
    current = plays[-1] if plays else None
    all_picks = [entry for entry in plays if is_pick(entry)]
    picks_before = all_picks[:-1] if (current and is_pick(current)) else all_picks

    blocked_ids: set[str] = set()
    if track_picks:
        blocked_ids.update(str(entry.get("id")) for entry in all_picks[-track_picks:]
                           if entry.get("id"))
    # The track on air is always out, even when it came from the rotation.
    if current and current.get("id"):
        blocked_ids.add(str(current["id"]))
    blocked_ids.update(str(track_id) for track_id in queued if track_id)

    artist_ids = ([str(entry.get("id") or "") for entry in picks_before[-artist_picks:]]
                  if artist_picks else [])
    if current and current.get("id"):
        artist_ids.append(str(current["id"]))
    artist_ids.extend(str(track_id) for track_id in queued)
    known_ids = [track_id for track_id in artist_ids if track_id]
    names = lib.artists_by_ids(known_ids) if known_ids else {}
    blocked_artists = {navidrome.name_key(name) for name in names.values() if name}
    if current:
        current_id = str(current.get("id") or "")
        if not names.get(current_id):
            # The ledger still knows the name when the track left the index.
            fallback = navidrome.name_key(str(current.get("artist") or ""))
            if fallback:
                blocked_artists.add(fallback)

    blocked_albums: set[str] = set()
    if albums:
        if current and current.get("id"):
            blocked_albums.add(lib.album_of(str(current["id"])))
        if queued:
            blocked_albums.add(lib.album_of(queued[0]))
        blocked_albums.discard("")
    return Guards(frozenset(blocked_ids), frozenset(blocked_artists),
                  frozenset(blocked_albums))


__all__ = ["Guards", "READ_PICKS", "Recent", "guards", "is_pick",
           "live_queued", "read_recent"]

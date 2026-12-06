"""The live exclusion set: what may not air again right now.

Recomputed at every pick. The on-air track and everything queued are always out;
on top of that the last 40 plays, the last 12 record artists and the album of the
track that just finished are excluded. A pick lands in the queue immediately, so
it is in the next pick's set before it has aired.

The windows only ever relax when the guards leave nothing to play; the on-air and
queued exclusions never do.
"""

from __future__ import annotations

from dataclasses import dataclass

from .. import mixer, navidrome, queue

TRACK_WINDOW = 40
ARTIST_WINDOW = 12


@dataclass(frozen=True)
class Recent:
    """The play ledger slice and the queued picks, read once per pick."""

    plays: tuple[dict, ...]
    queued: tuple[str, ...]

    @property
    def ids(self) -> list[str]:
        return [str(entry.get("id") or "") for entry in self.plays] + list(self.queued)


def read_recent(station, *, span: int | None = None, history=None,
                queued=None) -> Recent:
    span = span or max(TRACK_WINDOW, ARTIST_WINDOW, 1)
    plays = tuple(history if history is not None else queue.recent(station, span))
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


def guards(lib, station, *, track_window: int = TRACK_WINDOW,
           artist_window: int = ARTIST_WINDOW, albums: bool = True,
           recent: Recent | None = None, history: list | None = None,
           queued: list | None = None) -> Guards:
    """Build the exclusion set from the live queue and the play ledger.

    ``recent`` is the one ledger slice the picker already read; ``history`` and
    ``queued`` override the live state for a simulation.
    """
    if recent is None:
        recent = read_recent(station, span=max(track_window, artist_window, 1),
                             history=history, queued=queued)
    plays = list(recent.plays)
    queued = list(recent.queued)
    recent = plays[-track_window:] if track_window else []
    blocked_ids = {str(entry.get("id")) for entry in recent if entry.get("id")}
    # The on-air track is the last play, whether or not the window includes it.
    if plays and plays[-1].get("id"):
        blocked_ids.add(str(plays[-1]["id"]))
    blocked_ids |= {str(track_id) for track_id in queued if track_id}

    artist_ids = [str(entry.get("id") or "") for entry in plays[-artist_window:]]
    artist_ids += [str(track_id) for track_id in queued]
    names = lib.artists_by_ids(artist_ids) if artist_ids else {}
    blocked_artists = {navidrome.name_key(name) for name in names.values() if name}

    blocked_albums: set[str] = set()
    if albums:
        if plays:
            blocked_albums.add(lib.album_of(str(plays[-1].get("id") or "")))
        if queued:
            blocked_albums.add(lib.album_of(queued[0]))
        blocked_albums.discard("")
    return Guards(frozenset(blocked_ids), frozenset(blocked_artists),
                  frozenset(blocked_albums))

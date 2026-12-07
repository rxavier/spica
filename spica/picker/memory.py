"""The live exclusion set: what may not air again right now.

Recomputed at every pick. Only *picks* are evidence that somebody listened; the
fallback rotation is transport between picks, so it does not fill the repeat
windows. The one exception is the track on air right now: it is playing whether the
picker chose it or the rotation did, and someone may have just joined mid-song, so
it always joins the guard.

Windows are therefore counted in picks, not plays: the current track plus the last
40 picked tracks, and the current artist plus the last 11 picked artists. The
windows only ever relax when the guards leave nothing to play; the on-air and
queued exclusions never do.
"""

from __future__ import annotations

from dataclasses import dataclass

from .. import mixer, navidrome, queue

TRACK_PICKS = 40
ARTIST_PICKS = 11
# A station can run on rotation for days between listeners, so "the last 40 picks"
# may be far back in the play ledger. The tail read grows until it has enough picks;
# this cap keeps a pathological idle history from turning one pick into a full scan.
PICK_LOOKBACK_MAX = 50_000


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
    def ids(self) -> list[str]:
        return [str(entry.get("id") or "") for entry in self.plays] + list(self.queued)

    @property
    def picks(self) -> tuple[dict, ...]:
        return tuple(entry for entry in self.plays if is_pick(entry))


def _read_plays(station, need: int) -> tuple[dict, ...]:
    """The play tail, grown until it holds `need` picks or the ledger runs out."""
    want = max(1, need)
    grab = max(want * 2, 64)
    while True:
        plays = tuple(queue.recent(station, grab))
        if sum(1 for entry in plays if is_pick(entry)) >= want:
            return plays
        if len(plays) < grab or grab >= PICK_LOOKBACK_MAX:
            return plays
        grab = min(grab * 2, PICK_LOOKBACK_MAX)


def read_recent(station, *, history=None, queued=None, need: int = TRACK_PICKS) -> Recent:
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


def guards(lib, station, *, track_picks: int = TRACK_PICKS,
           artist_picks: int = ARTIST_PICKS, albums: bool = True,
           recent: Recent | None = None, history: list | None = None,
           queued: list | None = None) -> Guards:
    """Build the exclusion set from the live queue and the picks in the play ledger.

    ``recent`` is the one ledger slice the picker already read; ``history`` and
    ``queued`` override the live state for a simulation. ``track_picks`` and
    ``artist_picks`` are the ladder's relaxation knobs; zero means "current track
    only", never "nothing on air".
    """
    if recent is None:
        recent = read_recent(station, history=history, queued=queued)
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


__all__ = ["ARTIST_PICKS", "TRACK_PICKS", "Guards", "Recent", "guards", "is_pick",
           "live_queued", "read_recent"]

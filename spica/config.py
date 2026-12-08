"""Configuration: env for services, stations.json for the station rack."""

from __future__ import annotations

import json
import os
from dataclasses import dataclass
from pathlib import Path

STATE_DIR = Path(os.environ.get("SPICA_STATE", "./state"))
CONFIG_DIR = Path(os.environ.get("SPICA_CONFIG", "./config"))

# Navidrome is a service, not a filesystem dependency: the index is paged out of
# its Subsonic API and playback hands Liquidsoap a stream URL by id.
NAVIDROME_URL = os.environ.get("NAVIDROME_URL", "http://127.0.0.1:4533").rstrip("/")
NAVIDROME_USER = os.environ.get("NAVIDROME_USER", "")
NAVIDROME_PASS = os.environ.get("NAVIDROME_PASS", "")

# Where the picker reads listener counts from.
ICECAST_URL = os.environ.get("ICECAST_URL", "http://127.0.0.1:8020").rstrip("/")
# Where LIQUIDSOAP publishes to. Separate from ICECAST_URL because the mixer and
# the picker may see Icecast at different addresses (same container vs another).
ICECAST_OUTPUT_HOST = os.environ.get("ICECAST_OUTPUT_HOST", "icecast")
ICECAST_OUTPUT_PORT = int(os.environ.get("ICECAST_OUTPUT_PORT", "8000"))

# How the outside world reaches this station, without a trailing slash. Optional:
# without it the streams simply can't advertise a homepage in their icy-url header.
PUBLIC_URL = os.environ.get("SPICA_PUBLIC_URL", "").rstrip("/")

# Whether directories may index the stations. Off by default: a public URL is not
# consent to be listed, and a Tailscale install should never leak into a directory.
# This only sets the flags in streaminfo.json; Spica never submits a station anywhere.
INDEXABLE = os.environ.get("SPICA_INDEXABLE", "0").strip().lower() not in (
    "0", "false", "no", "off", ""
)

# MusicBrainz asks callers to identify themselves; the project's own name and URL are
# an honest default, and an operator can point it at their address instead.
MB_USER_AGENT = os.environ.get(
    "MB_USER_AGENT", "Spica/1.0 ( https://github.com/rxavier/spica )"
)

# --- audio analysis -------------------------------------------------------
# On by default. Without it the picker is a guarded random draw; with it, the
# worker extracts AcousticBrainz features and the picker scores them. The models
# are fetched into state/models on first use, never baked into the image.
ANALYSIS = os.environ.get("SPICA_ANALYSIS", "1").strip().lower() not in ("0", "false", "no", "off")
MODELS_DIR = STATE_DIR / "models"
EXTRACTOR_DIR = MODELS_DIR / "extractor"
# A worker image built from this tree carries a source-built extractor here
# (x86_64 only). If it is absent, or SPICA_EXTRACTOR points elsewhere, the
# worker falls back to fetching AcousticBrainz's published binary.
BUNDLED_EXTRACTOR = Path("/opt/spica-extractor/streaming_extractor_music")
EXTRACTOR_BINARY = os.environ.get("SPICA_EXTRACTOR", "").strip()
RANKER_DIR = MODELS_DIR / "ranker"
TAGGER_DIR = MODELS_DIR / "tagger"
# One backfill slice size for every kind: enough to make progress, few enough
# that the other jobs are not starved behind a multi-hour pass. The three sizes
# are tuned together, so this is a constant, not three knobs.
BACKFILL_SLICE = 200
ANALYSIS_SLICE = YEARS_SLICE = MB_SLICE = BACKFILL_SLICE
# Processes for one analysis job. Each loads the ranker (~7 MB); the extractor
# itself is one short-lived process per track.
ANALYSIS_WORKERS = int(os.environ.get("SPICA_ANALYSIS_WORKERS", "0")) or min(2, os.cpu_count() or 1)
# How much of a station must have an embedding before the ranker is trusted with
# it. Below this the station draws uniformly from its guards, so a half-analysed
# library is honestly random instead of half-model. A product decision, not a knob.
ANALYSIS_COVERAGE_FLOOR = 0.5
# Candidates scored per batch; bounds the intermediate arrays at any library size.
RANKER_CHUNK = 8192

# --- gain -----------------------------------------------------------------
# One static gain per track, taken from the extractor's replay gain. There is no
# measurement job and no store: the analysis pass already computed it, and
# nothing reads loudness as an intensity measure.
LOUDNESS = os.environ.get("SPICA_LOUDNESS", "1").strip().lower() not in ("0", "false", "no", "off")
LOUDNESS_TARGET_LUFS = float(os.environ.get("SPICA_LOUDNESS_TARGET", "-14"))
# The extractor reports a gain, not a peak, so a lift is capped conservatively.
# These are safety margins, not a taste: leave them alone.
LOUDNESS_MAX_BOOST_DB = 6.0
LOUDNESS_MAX_CUT_DB = 12.0


# --- web UI ---------------------------------------------------------------
# Admin side is one password; listener side is public by design.
ADMIN_PASSWORD = os.environ.get("SPICA_ADMIN_PASSWORD", "")
# Times are stored and rendered as UTC; the browser localises the `data-t` stamps.
SESSION_SECRET_FILE = STATE_DIR / ".session-secret"
SESSION_HOURS = 12
# Liquidsoap's control server, for restarting the mixer after a station change.
LIQ_TELNET = os.environ.get("LIQ_TELNET", "mixer:1234")
# Loop timings. These are tuned together with the picker's queue math; changing one
# without the others is how a station stacks picks or runs hours ahead. Constants.
POLL_S = 20
# Only used when Liquidsoap's control server is unreachable: without it the loop
# would pick a track every POLL_S and the picker would run hours ahead.
PICK_COOLDOWN = 240
# Tracks kept waiting in the mixer. Liquidsoap lists only what is waiting, so 1
# means "always have the next track ready": it then has a whole track to be fetched
# and decoded before it is needed, instead of arriving at the last second and losing
# the boundary to the pool.
KEEP_AHEAD = 1
# Nothing encodes until someone tunes in; a station that goes quiet is closed
# after this many seconds, so tuning back in within the window costs no wait.
IDLE_STOP_S = 90
# How often the worker compares the index with Navidrome's own scan mark.
REFRESH_CHECK_S = 900
# How often the Icecast status page is read into the snapshot everything shares.
# One read costs ~200 ms of wall clock, so this is the only place it happens; the
# page poll, /status and the picker all read the snapshot instead.
ICECAST_POLL_S = 2.0
# Shortest track any station will play. Silent gaps and interludes are tracks to
# the index but not music, so they are not eligible anywhere. The station browser
# can filter by length, but this floor is never optional.
MIN_TRACK_S = 30
# How long a MusicBrainz answer (including a miss) stands before it is asked again.
# One TTL for genres and years: both are upstream facts that change on the same scale.
MB_CACHE_TTL_S = 30 * 86400
MB_GENRES_TTL_S = MB_YEARS_TTL_S = MB_CACHE_TTL_S


# Three streams, one per codec, each at a bitrate that suits it. No knobs: the
# extension says what the stream is, so /<station>.mp3 and /<station>.opus cannot
# disagree with the encoder behind them.
CODEC_EXT = {"mp3": "mp3", "opus": "opus", "flac": "flac"}
CODEC_MEDIA = {"mp3": "audio/mpeg", "opus": "audio/ogg", "flac": "audio/ogg"}
CODEC_BITRATE = {"mp3": 192, "opus": 128}
CODEC_LABEL = {"mp3": "MP3 192k", "opus": "Opus 128k", "flac": "FLAC"}
CODECS = ("mp3", "opus", "flac")
DEFAULT_CODECS = ("mp3",)
# The rate the library is mostly in. Encoding at it saves the resample on every
# track — about 5% of what a stream costs — and changes nothing audible at these
# bitrates. Opus ignores it: 48 kHz is Opus's own rate.
STREAM_RATE = int(os.environ.get("SPICA_STREAM_RATE", "44100"))


DEFAULT_PICK_K = 16
DEFAULT_PICK_TEMPERATURE = 0.5


@dataclass(frozen=True)
class Station:
    id: str
    name: str
    # What players and directories can show beyond the name. Optional: a private
    # station needs none of it, and an empty value simply omits the field. `logo` is
    # either a path under the config directory (what an upload writes) or an absolute
    # URL to an image the operator hosts elsewhere. `tags` is the display genre line;
    # an empty value simply omits the genre.
    tagline: str = ""
    tags: tuple[str, ...] = ()
    language: str = ""
    country: str = ""
    logo: str = ""
    # The station's explicit line-up. No include anywhere means "the whole
    # library"; once anything is included, only included tracks play. Excludes
    # subtract from either mode. Artists are the record artist (album artist when
    # set, else track artist); albums and tracks are Navidrome ids.
    include_artists: tuple[str, ...] = ()
    exclude_artists: tuple[str, ...] = ()
    include_albums: tuple[str, ...] = ()
    exclude_albums: tuple[str, ...] = ()
    include_tracks: tuple[str, ...] = ()
    exclude_tracks: tuple[str, ...] = ()
    # Hard cuts applied after the line-up is resolved. They keep filler out even
    # when an included artist or album contains it. Unknown values are not a veto.
    year_from: int | None = None
    year_to: int | None = None
    min_duration: int | None = None
    max_duration: int | None = None
    min_popularity: int | None = None
    max_popularity: int | None = None
    # Hard cut on the tagger's instrumentalness. The tag ranges themselves are
    # table filters; this is the one tag that is also a station policy.
    exclude_instrumental: bool = False
    # Which streams the station publishes, as codec names. Empty means mp3 only.
    streams: tuple[str, ...] = ()
    # How the ranker turns scores into a pick: "topk" samples from the k best,
    # "argmax" takes the single best (deterministic). Temperature is the softmax
    # temperature before sampling.
    pick_mode: str = "topk"
    pick_k: int = DEFAULT_PICK_K
    pick_temperature: float = DEFAULT_PICK_TEMPERATURE
    # Program even while nobody is listening. The default is yes: the mixer's dummy
    # sink keeps the clock moving and the encoders are demand-gated, so the only cost
    # is the rank pass. A station can opt into picking only while a listener is there.
    always_pick: bool = True
    # Soft repeat penalties. Each toggle lowers the ranker score of a candidate
    # whose genre, year bucket or artist is common in the last REPEAT_WINDOW
    # picks, weighted toward the newest; an artist's first repeat is penalised
    # too. They never remove a candidate.
    penalize_genre: bool = False
    penalize_year: bool = True
    penalize_artist: bool = True
    # Soft penalty: prefer a candidate whose energy/valence is near the last aired track.
    penalize_transition: bool = False

    def __post_init__(self) -> None:
        if self.pick_mode not in ("topk", "argmax"):
            raise ValueError(f"unknown pick mode {self.pick_mode!r}")
        if not 1 <= self.pick_k <= 500:
            raise ValueError(f"pick_k must be 1..500, got {self.pick_k}")
        if not 0.05 <= self.pick_temperature <= 5.0:
            raise ValueError(
                f"pick_temperature must be 0.05..5, got {self.pick_temperature}")
        for name, value in (("min_duration", self.min_duration),
                            ("max_duration", self.max_duration)):
            if value is not None and value < 0:
                raise ValueError(f"{name} must be >= 0, got {value}")
        if (self.min_duration is not None and self.max_duration is not None
                and self.min_duration > self.max_duration):
            raise ValueError(
                f"min_duration {self.min_duration} > max_duration {self.max_duration}")
        for name, value in (("min_popularity", self.min_popularity),
                            ("max_popularity", self.max_popularity)):
            if value is not None and not 0 <= value <= 100:
                raise ValueError(f"{name} must be 0..100, got {value}")
        if (self.min_popularity is not None and self.max_popularity is not None
                and self.min_popularity > self.max_popularity):
            raise ValueError(
                f"min_popularity {self.min_popularity} > max_popularity {self.max_popularity}")

    @property
    def has_includes(self) -> bool:
        """False means the whole-library sentinel: nothing included, everything plays."""
        return bool(self.include_artists or self.include_albums or self.include_tracks)

    @property
    def stream_set(self) -> tuple[str, ...]:
        return self.streams or DEFAULT_CODECS

    def mount_for(self, codec: str) -> str:
        return f"/{self.id}.{CODEC_EXT.get(codec, 'mp3')}"

    @property
    def mounts(self) -> tuple[str, ...]:
        return tuple(self.mount_for(c) for c in self.stream_set)

    @property
    def mount(self) -> str:
        """The default stream: what /listen/<station> serves and the page plays."""
        return self.mounts[0]

    def has_codec(self, codec: str) -> bool:
        return codec in self.stream_set

    @property
    def advertised_genres(self) -> tuple[str, ...]:
        """The genre line players see: explicit tags, never the rule list."""
        return self.tags

    @property
    def pool_file(self) -> Path:
        return STATE_DIR / "pools" / f"{self.id}.m3u"

    @property
    def queue_file(self) -> Path:
        return STATE_DIR / "queue" / f"{self.id}.txt"

    @property
    def history_file(self) -> Path:
        return STATE_DIR / "history" / f"{self.id}.jsonl"

    @property
    def now_file(self) -> Path:
        """Where the mixer writes the track it has just started playing."""
        return STATE_DIR / "now" / f"{self.id}.txt"

def parse_tags(values) -> tuple[str, ...]:
    """Display tags as a clean, deduplicated list, from a list or a comma string."""
    if isinstance(values, str):
        values = values.replace(";", ",").split(",")
    seen: set[str] = set()
    out: list[str] = []
    for value in values or ():
        tag = " ".join(str(value or "").split())
        key = tag.lower()
        if tag and key not in seen:
            seen.add(key)
            out.append(tag)
    return tuple(out)


def parse_codecs(raw) -> tuple[str, ...]:
    """Read a station's stream list: codec names, in the order they were given.

    Accepts the {"codec": ..., "bitrate": ...} shape too, so a config written while
    bitrates were configurable still loads. An absent or unusable list means mp3,
    so an old stations.json keeps working without an edit.
    """
    wanted: set[str] = set()
    for entry in raw or ():
        if isinstance(entry, dict):
            entry = entry.get("codec")
        codec = str(entry or "").strip().lower()
        if codec in CODECS:
            wanted.add(codec)
    # Canonical order, so "the default is MP3 whenever it is on" holds for a file
    # someone wrote by hand as well as for the console's checkboxes.
    return tuple(c for c in CODECS if c in wanted) or DEFAULT_CODECS


def _names(values) -> tuple[str, ...]:
    """Artist names as written, deduplicated by the same key the picker uses."""
    from .names import name_key

    seen: set[str] = set()
    out: list[str] = []
    for value in values or ():
        name = str(value or "").strip()
        key = name_key(name)
        if key and key not in seen:
            seen.add(key)
            out.append(name)
    return tuple(out)


def _ids(values) -> tuple[str, ...]:
    seen: set[str] = set()
    out: list[str] = []
    for value in values or ():
        key = str(value or "").strip()
        if key and key not in seen:
            seen.add(key)
            out.append(key)
    return tuple(out)


def _int_or_none(value) -> int | None:
    try:
        return int(value) if value is not None else None
    except (TypeError, ValueError):
        return None


def station_from_dict(item: dict) -> Station:
    """One stations.json entry as the frozen Station the picker uses.

    The old genre/year/popularity keys are deliberately not read: the line-up is
    explicit now, so an old file means "whole library" until it is rewritten.
    """
    return Station(
        id=item["id"],
        name=item["name"],
        tagline=str(item.get("tagline") or "").strip(),
        tags=parse_tags(item.get("tags")),
        language=str(item.get("language") or "").strip(),
        country=str(item.get("country") or "").strip().upper(),
        logo=str(item.get("logo") or "").strip(),
        include_artists=_names(item.get("include_artists", ())),
        exclude_artists=_names(item.get("exclude_artists", ())),
        include_albums=_ids(item.get("include_albums", ())),
        exclude_albums=_ids(item.get("exclude_albums", ())),
        include_tracks=_ids(item.get("include_tracks", ())),
        exclude_tracks=_ids(item.get("exclude_tracks", ())),
        year_from=_int_or_none(item.get("year_from")),
        year_to=_int_or_none(item.get("year_to")),
        min_duration=_int_or_none(item.get("min_duration")),
        max_duration=_int_or_none(item.get("max_duration")),
        min_popularity=_int_or_none(item.get("min_popularity")),
        max_popularity=_int_or_none(item.get("max_popularity")),
        exclude_instrumental=bool(item.get("exclude_instrumental", False)),
        streams=parse_codecs(item.get("streams")),
        pick_mode=str(item.get("pick_mode") or "topk").lower(),
        pick_k=int(item.get("pick_k") or DEFAULT_PICK_K),
        pick_temperature=float(item.get("pick_temperature") or DEFAULT_PICK_TEMPERATURE),
        always_pick=bool(item.get("always_pick", True)),
        penalize_genre=bool(item.get("penalize_genre", False)),
        penalize_year=bool(item.get("penalize_year", True)),
        penalize_artist=bool(item.get("penalize_artist", True)),
        penalize_transition=bool(item.get("penalize_transition", False)),
    )


def load_stations(path: Path | None = None) -> list[Station]:
    path = path or (CONFIG_DIR / "stations.json")
    raw = json.loads(Path(path).read_text(encoding="utf-8"))
    return [station_from_dict(item) for item in raw["stations"]]

def ensure_dirs() -> None:
    for sub in ("pools", "queue", "history", "logs", "now"):
        (STATE_DIR / sub).mkdir(parents=True, exist_ok=True)



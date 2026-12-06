"""Configuration: env for services, stations.json for the station rack."""

from __future__ import annotations

import json
import os
from dataclasses import dataclass
from pathlib import Path
from zoneinfo import ZoneInfo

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

# Optional enrichment providers (see radio/enrich.py). Both are optional: with
# neither, the picker works from names, genre and year alone.
# MusicBrainz asks callers to identify themselves; the project's own name and URL are
# an honest default, and an operator can point it at their address instead.
MB_USER_AGENT = os.environ.get(
    "MB_USER_AGENT", "Spica/1.0 ( https://github.com/rxavier/spica )"
)
LASTFM_KEY = os.environ.get("LASTFM_KEY", "")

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
# Tracks per job slice: enough to make progress, few enough that genre and
# MusicBrainz work is not starved behind a multi-hour backfill.
ANALYSIS_SLICE = int(os.environ.get("SPICA_ANALYSIS_SLICE", "200"))
# Processes for one analysis job. Each loads the ranker (~7 MB); the extractor
# itself is one short-lived process per track.
ANALYSIS_WORKERS = int(os.environ.get("SPICA_ANALYSIS_WORKERS", "0")) or min(2, os.cpu_count() or 1)
# How much of a station must have an embedding before the ranker is trusted with
# it. Below this the station draws uniformly from its guards, so a half-analysed
# library is honestly random instead of half-model.
ANALYSIS_COVERAGE_FLOOR = float(os.environ.get("SPICA_ANALYSIS_COVERAGE", "0.5"))
# Candidates scored per batch; bounds the intermediate arrays at any library size.
RANKER_CHUNK = int(os.environ.get("SPICA_RANKER_CHUNK", "8192"))

# --- gain -----------------------------------------------------------------
# One static gain per track, taken from the extractor's replay gain. There is no
# measurement job and no store: the analysis pass already computed it, and
# nothing reads loudness as an intensity measure.
LOUDNESS = os.environ.get("SPICA_LOUDNESS", "1").strip().lower() not in ("0", "false", "no", "off")
LOUDNESS_TARGET_LUFS = float(os.environ.get("SPICA_LOUDNESS_TARGET", "-14"))
# The extractor reports a gain, not a peak, so a lift is capped conservatively.
LOUDNESS_MAX_BOOST_DB = float(os.environ.get("SPICA_LOUDNESS_MAX_BOOST", "6"))
LOUDNESS_MAX_CUT_DB = float(os.environ.get("SPICA_LOUDNESS_MAX_CUT", "12"))


# --- web UI ---------------------------------------------------------------
# Admin side is one password; listener side is public by design.
ADMIN_PASSWORD = os.environ.get("SPICA_ADMIN_PASSWORD", "")
# The console's fallback clock, for a page before the browser has localised its
# data-t stamps. `SPICA_TZ` is the station's own timezone, not the listener's.
LOCAL_TZ = ZoneInfo(os.environ.get("SPICA_TZ", "America/Montevideo"))
SESSION_SECRET_FILE = STATE_DIR / ".session-secret"
SESSION_HOURS = 12
# Liquidsoap's control server, for restarting the mixer after a station change.
LIQ_TELNET = os.environ.get("LIQ_TELNET", "mixer:1234")
# How far ahead the picker keeps each listened-to station.
# Poll interval for the loop, seconds.
POLL_S = int(os.environ.get("POLL_S", "20"))
# Only used when Liquidsoap's control server is unreachable: without it the loop
# would pick a track every POLL_S and the picker would run hours ahead.
PICK_COOLDOWN = int(os.environ.get("PICK_COOLDOWN", "240"))
# Tracks kept waiting in the mixer. Liquidsoap lists only what is waiting, so 1
# means "always have the next track ready": it then has a whole track to be fetched
# and decoded before it is needed, instead of arriving at the last second and losing
# the boundary to the pool.
KEEP_AHEAD = int(os.environ.get("KEEP_AHEAD", "1"))
# Nothing encodes until someone tunes in; a station that goes quiet is closed
# after this many seconds, so tuning back in within the window costs no wait.
IDLE_STOP_S = int(os.environ.get("IDLE_STOP_S", "90"))
# How often the worker compares the index with Navidrome's own count.
REFRESH_CHECK_S = int(os.environ.get("REFRESH_CHECK_S", "900"))
# How often the Icecast status page is read into the snapshot everything shares.
# One read costs ~200 ms of wall clock, so this is the only place it happens; the
# page poll, /status and the picker all read the snapshot instead.
ICECAST_POLL_S = float(os.environ.get("ICECAST_POLL_S", "2"))
# Shortest track a station will play. An album's silent gaps, a four-second interlude
# and a hidden "silence" file are all tracks to the index, and the rotation aired one
# of them fifty-two times: they are not music, so they are not eligible anywhere —
# pool, candidates, tools. Zero turns the rule off.
MIN_TRACK_S = int(os.environ.get("SPICA_MIN_TRACK", "30"))
# How long a MusicBrainz genre miss stands before the artist is asked about again. A miss
# is cached as an empty answer, because leaving no trace is what made the follow-up queue
# a forty-artist job on every refresh indefinitely. Long enough to stop the loop, short
# enough that an artist edited upstream comes back.
MB_GENRES_TTL_S = int(float(os.environ.get("SPICA_MB_GENRES_DAYS", "30")) * 86400)
# The same rule for release years: an album MusicBrainz has no date for is remembered
# as checked, or the years job would re-ask the same unfindable records on every tick.
MB_YEARS_TTL_S = int(float(os.environ.get("SPICA_MB_YEARS_DAYS", "30")) * 86400)
# How much of the playable library must carry a MusicBrainz first-release year before
# the *automatic* analysis job runs. Below it, the years job is still filling the gap
# and embedding now would bake in the album year instead. Manual jobs ignore this.
YEAR_COVERAGE_FLOOR = float(os.environ.get("SPICA_YEAR_COVERAGE", "0.9"))


# Three streams, one per codec, each at a bitrate that suits it. No knobs: the
# extension says what the stream is, so /<station>.mp3 and /<station>.opus cannot
# disagree with the encoder behind them.
CODEC_EXT = {"mp3": "mp3", "opus": "opus", "flac": "flac"}
CODEC_MEDIA = {"mp3": "audio/mpeg", "opus": "audio/ogg", "flac": "audio/ogg"}
CODEC_BITRATE = {"mp3": 192, "opus": 128}
CODEC_LABEL = {"mp3": "MP3 192k", "opus": "Opus 128k", "flac": "FLAC"}
CODECS = ("mp3", "opus", "flac")
DEFAULT_CODECS = ("mp3",)


@dataclass(frozen=True)
class Station:
    id: str
    name: str
    # What may play. An empty genre list means "the whole library"; an empty
    # artist list means "anyone". When both are given a track has to clear both,
    # and the exclusions always win over everything.
    genres: tuple[str, ...] = ()
    artists: tuple[str, ...] = ()
    exclude_genres: tuple[str, ...] = ()
    exclude_artists: tuple[str, ...] = ()
    year_from: int | None = None
    year_to: int | None = None
    # Station-level duration bounds, in seconds. None means no bound; an unknown
    # duration (0) is left alone, like the other no-data rules.
    min_duration: int | None = None
    max_duration: int | None = None
    # Relative popularity band, as percentiles inside the artist's own tracks
    # (0 = least played, 100 = most). None means no bound. Artists with too little
    # data are ignored by the filter rather than starved.
    min_popularity: int | None = None
    max_popularity: int | None = None
    # Which streams the station publishes, as codec names. Empty means mp3 only.
    streams: tuple[str, ...] = ()
    # How the ranker turns scores into a pick: "topk" samples from the k best,
    # "argmax" takes the single best (deterministic). Temperature is the softmax
    # temperature before sampling.
    pick_mode: str = "topk"
    pick_k: int = 32
    pick_temperature: float = 1.0
    # Soft repeat penalties. Each toggle lowers the ranker score of a candidate
    # whose genre, year bucket or artist is common in the last REPEAT_WINDOW
    # picks. They never remove a candidate.
    penalize_genre: bool = False
    penalize_year: bool = False
    penalize_artist: bool = False
    # Hard filter: drop candidates whose tagger instrumentalness clears 0.8.
    exclude_instrumental: bool = False
    # Soft penalty: prefer a candidate whose energy/valence is near the recent picks.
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


def load_stations(path: Path | None = None) -> list[Station]:
    path = path or (CONFIG_DIR / "stations.json")
    raw = json.loads(Path(path).read_text(encoding="utf-8"))
    out: list[Station] = []
    for item in raw["stations"]:
        out.append(
            Station(
                id=item["id"],
                name=item["name"],
                genres=tuple(item.get("include_genres", ()) or ()),
                artists=tuple(item.get("include_artists", ()) or ()),
                exclude_genres=tuple(item.get("exclude_genres", ()) or ()),
                exclude_artists=tuple(item.get("exclude_artists", ()) or ()),
                year_from=item.get("year_from"),
                year_to=item.get("year_to"),
                min_duration=item.get("min_duration"),
                max_duration=item.get("max_duration"),
                min_popularity=item.get("min_popularity"),
                max_popularity=item.get("max_popularity"),
                streams=parse_codecs(item.get("streams")),
                pick_mode=str(item.get("pick_mode") or "topk").lower(),
                pick_k=int(item.get("pick_k") or 32),
                pick_temperature=float(item.get("pick_temperature") or 1.0),
                penalize_genre=bool(item.get("penalize_genre", False)),
                penalize_year=bool(item.get("penalize_year", False)),
                penalize_artist=bool(item.get("penalize_artist", False)),
                exclude_instrumental=bool(item.get("exclude_instrumental", False)),
                penalize_transition=bool(item.get("penalize_transition", False)),
            )
        )
    return out


def ensure_dirs() -> None:
    for sub in ("pools", "queue", "history", "logs", "now"):
        (STATE_DIR / sub).mkdir(parents=True, exist_ok=True)


# ------------------------------------------------------------- metadata providers
#
# Last.fm and MusicBrainz have their own keys/contacts, and an operator should not
# have to edit a container's environment to add one. The environment is the
# default; config/providers.json wins, including an empty Last.fm key (a deliberate
# "off" that an env default must not undo).
def _providers_file() -> Path:
    return CONFIG_DIR / "providers.json"


_provider_cache: tuple[Path, int | None, dict] | None = None


def provider_settings() -> dict:
    """The Last.fm key and MusicBrainz contact, cached until the file changes.

    Every enrichment request asks for these, and re-reading the JSON each time was
    pure overhead. The cache is keyed by the file path and mtime so a test fixture
    that moves CONFIG_DIR, or a hand edit, is still seen.
    """
    global _provider_cache
    path = _providers_file()
    try:
        stamp = path.stat().st_mtime_ns
    except OSError:
        stamp = None
    if _provider_cache is not None:
        cached_path, cached_stamp, cached = _provider_cache
        if cached_path == path and cached_stamp == stamp:
            return cached

    out = {"lastfm_key": LASTFM_KEY, "mb_user_agent": MB_USER_AGENT}
    try:
        raw = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        _provider_cache = (path, stamp, out)
        return out
    if not isinstance(raw, dict):
        _provider_cache = (path, stamp, out)
        return out
    if "lastfm_key" in raw:
        out["lastfm_key"] = str(raw.get("lastfm_key") or "").strip()
    agent = str(raw.get("mb_user_agent") or "").strip()
    if agent:
        out["mb_user_agent"] = agent
    _provider_cache = (path, stamp, out)
    return out


def save_provider_settings(lastfm_key: str, mb_user_agent: str) -> None:
    global _provider_cache
    CONFIG_DIR.mkdir(parents=True, exist_ok=True)
    payload = {
        "lastfm_key": str(lastfm_key or "").strip(),
        "mb_user_agent": str(mb_user_agent or "").strip(),
    }
    Path(_providers_file()).write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
    try:
        Path(_providers_file()).chmod(0o600)
    except OSError:
        pass
    _provider_cache = None

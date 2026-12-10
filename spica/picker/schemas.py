"""What one pick is, once the ranker (or the fallback) has chosen."""

from __future__ import annotations

from dataclasses import dataclass, field

from .. import navidrome


@dataclass
class Pick:
    track: navidrome.Track
    # The one line the console shows under the song. No model wrote it.
    reason: str = ""
    # "topk", "argmax", "random" or "random-partial".
    strategy: str = ""
    coverage: float | None = None
    score: float | None = None
    # The chosen track's score after the soft penalties, and what each axis cost.
    post: float | None = None
    # The best raw score before repeat penalties, to see what they cost.
    ceiling: float | None = None
    # The effective year the model saw: MusicBrainz first, then the album.
    year: int | None = None
    # Per-axis logit cost on the chosen track, e.g. {"year": 2.6, "artist": 0.0}.
    penalty_detail: dict[str, float] = field(default_factory=dict)
    # The year-escape guard fired for this pick. A hard guard, not a penalty.
    year_escape: bool = False
    # Where the chosen track sat inside its artist's own score ranking: 1 is the
    # artist's argmax, larger means the within-artist draw moved off the top.
    artist_rank: int | None = None
    candidates: int = 0
    # The repeat-penalty toggles that were on, e.g. ("genre", "artist").
    penalties: tuple[str, ...] = ()
    # The ranked candidates behind the choice: {"id", "artist", "title", "year",
    # "raw", "score"}.
    top: tuple[dict[str, object], ...] = ()

    def detail(self) -> dict:
        values = {
            "strategy": self.strategy,
            "coverage": self.coverage,
            "score": self.score,
            "post": self.post,
            "ceiling": self.ceiling,
            "year": self.year,
            "penalty_detail": self.penalty_detail or None,
            "year_escape": self.year_escape or None,
            "artist_rank": self.artist_rank,
            "candidates": self.candidates,
            "penalties": list(self.penalties),
            "top": list(self.top),
        }
        return {key: value for key, value in values.items() if value is not None}

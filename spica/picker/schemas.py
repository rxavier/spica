"""What one pick is, once the ranker (or the fallback) has chosen."""

from __future__ import annotations

from dataclasses import dataclass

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
    # The best raw score before repeat penalties, to see what they cost.
    ceiling: float | None = None
    candidates: int = 0
    # The repeat-penalty toggles that were on, e.g. ("genre", "artist").
    penalties: tuple[str, ...] = ()
    # The ranked candidates behind the choice: {"id", "artist", "title", "score"}.
    top: tuple[dict[str, object], ...] = ()

    def detail(self) -> dict:
        values = {
            "strategy": self.strategy,
            "coverage": self.coverage,
            "score": self.score,
            "ceiling": self.ceiling,
            "candidates": self.candidates,
            "penalties": list(self.penalties),
            "top": list(self.top),
        }
        return {key: value for key, value in values.items() if value is not None}

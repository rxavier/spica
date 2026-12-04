"""What one pick is, once the ranker (or the fallback) has chosen."""

from __future__ import annotations

from dataclasses import dataclass

from .. import navidrome


@dataclass
class Pick:
    track: navidrome.Track
    # The one line the console shows under the song. No model wrote it.
    reason: str = ""
    # "topk", "argmax", "random", "random-partial" or "relaxed".
    strategy: str = ""
    coverage: float | None = None
    score: float | None = None
    candidates: int = 0

    def detail(self) -> dict:
        return {
            "strategy": self.strategy,
            "coverage": self.coverage,
            "score": self.score,
            "candidates": self.candidates,
        }

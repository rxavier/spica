# Re-review — PR #224, commit `495fbc3`

Branch: `feat/uniform-repeat-penalty-ramp` → `main`
Previous review: commit `36a7327` (see git history of this file, or the conversation record).
Verdict: **approve.** All six findings are addressed; one duplication nit remains and is not
worth another round.

Checked: full `uv run pytest` green (1 skip), `uv lock --check` clean, and I deliberately broke
the new integration test by removing `album_artist` from `recent_counts`' column list — it goes
red, which is the point of that test. Restored.

## Findings from the first review, resolved

| # | Finding | Resolution |
|---|---|---|
| 1 | Artist axis can never reach the 8-logit ceiling; at 3–4 airings the old formula was harsher | Docs now say it explicitly: "tops out around **4 logits** in normal operation" (README), "tops out near 4 logits because the guard caps an artist at four airings" (glossary), and the module docstring derives the four airings. The ramp is still 1.0, so the astro turf is gone but the top end stays deliberately linear rather than punitive. Tradeoff stated, not hidden. |
| 2 | "Saturates" was not what the code did — linear and unclamped, artist could run past 8 in the ladder's last rungs | Formula is now `min(CAP, RAMP[axis] × count)`; `axis_penalty` clamps, and `test_every_axis_reaches_the_same_cap` asserts both the reach and `axis_penalty(axis, 400) == CAP`. README explains the cap is there for the ladder case. |
| 3 | `recent_counts`' `album_artist` SELECT untested; the fallback would hide its removal | `test_recent_counts_keys_the_album_artist_through_the_index` (`tests/test_rank.py`) goes through the real DB and fails if the column is dropped — verified by hand. |
| 4 | `artist_key` KeyError on a row with neither key | Both keys are now checked; `test_a_row_with_no_artist_has_no_key` covers it. |
| 5 | PR body said the ladder "keeps the artist window at 11" | Not part of the code diff; the same fact ("the guard ladder zeroes the artist window when the library is nearly exhausted") is now in the module docstring and README, which is where it matters. |
| 6 | `names.py` advertised an `artist_key` that lived elsewhere; naming collision | Docstring updated to `name_key` only, and the helper was renamed `effective_artist`, which reads consistently next to `effective_year`. The test name `test_the_artist_key_is_the_guard_key` still uses the generic phrase but now tests `effective_artist` — fine. |

## One remaining nit (non-blocking)

`RAMP` hardcodes `CAP / 40` twice while `REPEAT_WINDOW = 40` sits two lines above
(`spica/picker/penalties.py:53-57`). If the window ever moves, the two genre/year ramps would
silently keep dividing by the old number:

```python
RAMP = {
    "genre": CAP / REPEAT_WINDOW,
    "year": CAP / REPEAT_WINDOW,
    "artist": CAP / 8,
}
```

Also in the comment above `RAMP`, "an artist with eight airings" is the denominator's
justification, but a reader skimming just that comment could take eight as the design maximum;
the docstring below already corrects it, so this is cosmetic.

## Summary

The behaviour changed in the direction the PR describes, the docs now describe the real
numbers (first repeat priced, artist axis ~4 logits, hard cap), and the test that protects the
actual bug — guest credits being counted as separate artists — exists and is fail-sensitive.
Ship it.

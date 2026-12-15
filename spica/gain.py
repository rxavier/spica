"""One static gain per track, from the extractor's replay gain.

The analysis pass already reports ``metadata.audio_properties.replay_gain``, the
dB offset that brings the track to ReplayGain's -18 LUFS reference. This module
turns that into a gain toward the station target and puts it on the request URI,
where Liquidsoap's ``amplify`` reads it.

There is no measurement job and no store: one source of gain, computed once
alongside the features. The extractor reports no peak, so a lift is capped at
``LOUDNESS_MAX_BOOST_DB`` rather than computed from headroom.
"""

from __future__ import annotations

from . import config

REPLAYGAIN_REFERENCE_LUFS = -18.0
ANNOTATION = "liq_amplify"


def lufs(replay_gain: float | None) -> float | None:
    """Integrated loudness from the extractor's replay gain."""
    if replay_gain is None:
        return None
    return REPLAYGAIN_REFERENCE_LUFS - float(replay_gain)


def db(replay_gain: float | None) -> float | None:
    """The gain to add, or None when it is unknown or normalisation is off."""
    if not config.LOUDNESS or replay_gain is None:
        return None
    loudness = lufs(replay_gain)
    gain = config.LOUDNESS_TARGET_LUFS - loudness
    gain = max(min(gain, config.LOUDNESS_MAX_BOOST_DB), -config.LOUDNESS_MAX_CUT_DB)
    return round(gain, 1)


def annotate(uri: str, replay_gain: float | None) -> str:
    """Put the gain on a request URI in Liquidsoap's annotate format."""
    gain = db(replay_gain)
    if not uri or gain is None:
        return uri
    return f'annotate:{ANNOTATION}="{gain:.1f} dB":{uri}'


def with_cue(uri: str, seconds: float) -> str:
    """Start a request `seconds` into the track, before playback begins.

    Liquidsoap applies `liq_cue_in` while resolving the request, so this is a real
    cue-in rather than a seek after audio has started — no audible jump at a
    synthetic-to-live handoff.
    """
    if not uri:
        return uri
    cue = f"liq_cue_in={max(0.0, float(seconds)):.1f}"
    if uri.startswith("annotate:"):
        body = uri[len("annotate:"):]
        meta, sep, rest = body.partition(":")
        if sep:
            return f"annotate:{cue},{meta}:{rest}"
    return f"annotate:{cue}:{uri}"

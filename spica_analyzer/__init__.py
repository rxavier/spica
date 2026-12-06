"""AcousticBrainz feature extraction.

This package is the AGPL half of Spica: it runs Essentia's published v2.1_beta2
extractor and flattens its low-level output. The picker package (``spica``) is MIT
and must not import it. See NOTICE.
"""

from __future__ import annotations

__all__ = ["extractor", "pipeline"]

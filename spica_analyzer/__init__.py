"""AcousticBrainz feature extraction and the Gaia high-level chain.

This package is the AGPL / non-commercial half of Spica: it runs Essentia's
published v2.1_beta2 extractor and applies MTG's beta1 SVM models. The picker
package (``spica``) is MIT and must not import it. See NOTICE.
"""

from __future__ import annotations

__all__ = ["extractor", "pipeline"]

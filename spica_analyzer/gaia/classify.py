# SPDX-License-Identifier: AGPL-3.0-or-later
"""Classify lowlevel features into the 71-dimension flavor vector.

Vendored from Lempi (github.com/MangoCats/Lempi, tools/gaia_classify.py at
d7280eb1d11c0584b7651214626e514d32df9b96, AGPL-3.0-or-later), with the model
directory made explicit, a column-ordered vector helper added, and the CLI
removed. See ../NOTICE.

Load the 18 chains once (83 MB of models, several seconds), then map any
lowlevel JSON to the same highlevel values AcousticBrainz publishes.

The class names are the ones the released ranker's ``highlevel_columns`` use
(``hl_<classifier>_<class>``), so :meth:`Classifier.vector` is the whole bridge.
"""

from __future__ import annotations

from pathlib import Path

import numpy as np

from . import history as gh
from . import svm as gp

CHAINS = 18


class ModelsMissing(RuntimeError):
    """Fewer classifier models than the 18 flavor needs. Raised rather than
    classifying with what is there: with none, every passage would come out
    "classified" into nothing, be cached, and never be tried again."""


class Chain:
    """One classifier: its transform chain and its SVM, ready to apply."""

    def __init__(self, path: Path):
        self.name = path.stem
        self.steps = gh.normalize_coeffs(path)
        self.enums = gh.enum_maps(path)
        self.gauss = gh.gaussianize_tables(path)
        enames = gp.enumerated_descriptors(path)
        self.order = sorted(list(self.steps[0].keys()) + enames)
        self.model = gp.SvmModel(gh.extract_svm_model(path))
        self.classes = gh.class_mapping(path)

    def apply(self, features: dict, strings: dict) -> dict[str, float]:
        x = gp.build_vector(
            features, self.steps, self.order, strings, self.enums, self.gauss,
        )
        pr = self.model.probability(x)
        # Label VALUE indexes the sorted class names, not label position
        # [LOG-FEX-102] -- the bug that made six classifiers look broken.
        return {self.classes[i]: pr.get(i, 0.0) for i in range(len(self.classes))}


class Classifier:
    """All 18 chains, loaded once."""

    def __init__(self, model_dir: str | Path):
        found = sorted(Path(model_dir).glob("*.history"))
        if len(found) != CHAINS:
            raise ModelsMissing(
                f"{len(found)} of {CHAINS} flavor classifier models found in "
                f"{model_dir}")
        self.chains = [Chain(p) for p in found]

    def classify(self, doc: dict) -> dict[str, dict[str, float]]:
        # Flatten once for all 18 chains: every chain reads the same pool.
        features = gp.flatten(doc)
        strings = gp.flatten_strings(doc)
        return {c.name: c.apply(features, strings) for c in self.chains}

    def vector(self, doc: dict, columns: list[str]) -> np.ndarray:
        """The 71 probabilities in the ranker's column order."""
        out: dict[str, float] = {}
        for chain, probabilities in self.classify(doc).items():
            for cls, value in probabilities.items():
                out[f"hl_{chain}_{cls}"] = value
        return np.array([out.get(name, 0.0) for name in columns], dtype=np.float32)

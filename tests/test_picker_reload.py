"""A model swap must drop the caches keyed by the old model."""

from __future__ import annotations

from spica import config
from spica.picker import context


def test_a_changed_model_id_drops_the_loaded_ranker_and_embeddings(monkeypatch):
    monkeypatch.setattr(config, "ANALYSIS", True)
    monkeypatch.setattr(context.ranker_module, "model_id", lambda directory: "a")
    caches = context.LibraryCaches(conn=object())
    assert caches.model() == "a"
    # Pretend a model and its embeddings are loaded for "a".
    caches._ranker = object()
    caches._embeddings = object()

    monkeypatch.setattr(context.ranker_module, "model_id", lambda directory: "b")
    assert caches.model() == "b"
    assert caches._ranker is None
    assert caches._embeddings is None

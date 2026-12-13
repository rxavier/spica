"""A model change queues the caches it invalidates."""

from __future__ import annotations

import sqlite3

from spica import jobs, worker
from spica.queries import jobs as job_queries


class _Store:
    def close(self) -> None:
        pass


def _conn():
    conn = sqlite3.connect(":memory:")
    conn.row_factory = sqlite3.Row
    jobs.ensure_schema(conn)
    return conn


def _fake_modules(monkeypatch, *, remaining: int, pending: int) -> None:
    monkeypatch.setattr(worker.config, "ANALYSIS", True)
    monkeypatch.setattr(worker.ranker_module, "fetch", lambda *a, **k: None)
    monkeypatch.setattr(worker.tagger_module, "fetch", lambda *a, **k: None)
    monkeypatch.setattr(worker.ranker_module, "model_id", lambda directory: "model-1")
    monkeypatch.setattr(worker.features, "connect", lambda **k: _Store())
    monkeypatch.setattr(worker.features, "embedding_coverage",
                        lambda index_conn, store, model: {"remaining": remaining})
    monkeypatch.setattr(worker.tag_store, "current_version_or_none", lambda: "v1")
    monkeypatch.setattr(worker.tag_queries, "pending", lambda store, version: pending)


def test_model_change_queues_reembed_and_retag(monkeypatch):
    conn = _conn()
    _fake_modules(monkeypatch, remaining=5, pending=7)
    worker.queue_model_work(conn)
    assert job_queries.pending(conn, "reembed") is not None
    assert job_queries.pending(conn, "retag") is not None


def test_complete_caches_queue_nothing(monkeypatch):
    conn = _conn()
    _fake_modules(monkeypatch, remaining=0, pending=0)
    worker.queue_model_work(conn)
    assert job_queries.pending(conn, "reembed") is None
    assert job_queries.pending(conn, "retag") is None


def test_analysis_off_queues_nothing(monkeypatch):
    conn = _conn()
    _fake_modules(monkeypatch, remaining=9, pending=9)
    monkeypatch.setattr(worker.config, "ANALYSIS", False)
    worker.queue_model_work(conn)
    assert job_queries.pending(conn, "reembed") is None
    assert job_queries.pending(conn, "retag") is None

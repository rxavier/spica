"""Job kinds: one registry, and nothing ships half-registered."""

from __future__ import annotations

import re
from pathlib import Path

from spica import jobs, worker


def test_every_kind_has_a_handler():
    assert set(worker.HANDLERS) == set(jobs.KINDS)
    assert all(jobs.KIND_LABELS[kind] for kind in jobs.KINDS)
    assert jobs.SLICED <= set(jobs.KINDS)


def test_the_admin_buttons_only_name_real_kinds():
    template = Path(__file__).resolve().parent.parent / "spica" / "templates" / "admin_library.html"
    text = template.read_text(encoding="utf-8")
    kinds = set(re.findall(r'name="kind" value="([^"]+)"', text))
    assert kinds, "the library page should still have job buttons"
    assert kinds <= set(jobs.KINDS), f"unknown job kind(s) in the admin page: {kinds - set(jobs.KINDS)}"


def test_the_due_helper_shares_the_pending_and_failure_rules(monkeypatch):
    import time

    from spica import worker

    monkeypatch.setattr(worker.job_queries, "pending", lambda conn, kind: {"id": 1})
    assert worker._due(None, "analysis", True, lambda: 1) is False

    monkeypatch.setattr(worker.job_queries, "pending", lambda conn, kind: None)
    monkeypatch.setattr(
        worker.jobs, "last",
        lambda conn, kind: {"status": "failed", "finished_at": str(int(time.time()))},
    )
    assert worker._due(None, "analysis", True, lambda: 1) is False

    monkeypatch.setattr(worker.jobs, "last", lambda conn, kind: None)
    assert worker._due(None, "analysis", True, lambda: 1) is True
    assert worker._due(None, "analysis", True, lambda: 0) is False
    assert worker._due(None, "analysis", False, lambda: 1) is False


def test_analysis_is_queued_alongside_a_network_followup(monkeypatch):
    from spica import worker

    queued: list[str] = []
    monkeypatch.setattr(worker, "_analysis_due", lambda conn: True)
    monkeypatch.setattr(worker.jobs, "create", lambda conn, kind: queued.append(kind))
    monkeypatch.setattr(worker.jobs, "last", lambda conn, kind: None)
    monkeypatch.setattr(
        worker, "FOLLOWUPS",
        (("years", lambda conn: 3, "years waiting"),
         ("musicbrainz", lambda conn: 3, "genres waiting"),
         ("popularity", lambda conn: 3, "popularity waiting")),
    )

    assert worker.queue_followups(None, {}) is True
    assert queued == ["years", "analysis"], (
        "one network job per pass, but analysis goes in behind it, not last")


def test_analysis_is_not_queued_without_an_extractor(monkeypatch):
    from spica import worker
    from spica_analyzer import extractor

    monkeypatch.setattr(extractor, "available", lambda **kwargs: False)
    monkeypatch.setattr(worker, "_ANALYSIS_UNAVAILABLE", False)
    assert worker._analysis_due(None) is False


def test_refresh_keeps_the_store_when_albums_failed(monkeypatch):
    from spica import config, features, navidrome, pool
    from spica.worker_jobs import refresh

    pruned: list[int] = []
    monkeypatch.setattr(refresh.jobs, "progress", lambda *a, **k: None)
    monkeypatch.setattr(
        navidrome, "rebuild_index",
        lambda conn, log=print: navidrome.IndexResult(10, 1, 2))
    monkeypatch.setattr(features, "prune_library",
                        lambda conn: pruned.append(1) or 0)
    monkeypatch.setattr(config, "load_stations", lambda: [])
    monkeypatch.setattr(pool, "write_pools",
                        lambda conn, stations, log=print: {})

    result = refresh.run_refresh(None, 1, log=lambda *a: None)
    assert result == {"tracks": 10, "pools": {}, "pruned": 0}
    assert pruned == [], "a partial index must not trigger a prune"


def test_job_times_are_epoch_and_carry_a_local_fallback(tmp_path, monkeypatch):
    from zoneinfo import ZoneInfo

    from spica import config, jobs, navidrome

    monkeypatch.setattr(config, "LOCAL_TZ", ZoneInfo("UTC"))
    conn = navidrome.connect(tmp_path / "index.db")
    job_id = jobs.create(conn, "refresh")
    jobs.claim(conn)
    jobs.finish(conn, job_id, {})

    stored = conn.execute("SELECT * FROM jobs WHERE id = ?", (job_id,)).fetchone()
    assert isinstance(stored["finished_at"], int), "epoch seconds, not a formatted string"

    recent = jobs.recent(conn, 1)[0]
    assert recent["finished_iso"].endswith("Z")
    assert len(recent["finished_local"]) == 16, "YYYY-MM-DD HH:MM"
    assert recent["finished_local"] == recent["finished_iso"][:16].replace("T", " ")

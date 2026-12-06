"""The provider HTTP client: retries, and the errors it must not retry."""

from __future__ import annotations

import json
import urllib.error

from spica import enrich


class _Response:
    def __init__(self, payload: dict) -> None:
        self.payload = payload

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def read(self) -> bytes:
        return json.dumps(self.payload).encode()


def _http_error(url: str, code: int) -> urllib.error.HTTPError:
    return urllib.error.HTTPError(url, code, "nope", {}, None)


def test_a_retryable_status_is_tried_again(monkeypatch):
    calls: list[str] = []

    def fake_urlopen(request, timeout=0):
        calls.append(request.full_url)
        if len(calls) < 3:
            raise _http_error(request.full_url, 503)
        return _Response({"ok": True})

    monkeypatch.setattr(enrich.urllib.request, "urlopen", fake_urlopen)
    monkeypatch.setattr(enrich.time, "sleep", lambda seconds: None)

    assert enrich._http_json("https://provider/x", attempts=3) == {"ok": True}
    assert len(calls) == 3


def test_a_client_error_is_raised_at_once(monkeypatch):
    calls: list[str] = []

    def fake_urlopen(request, timeout=0):
        calls.append(request.full_url)
        raise _http_error(request.full_url, 404)

    monkeypatch.setattr(enrich.urllib.request, "urlopen", fake_urlopen)

    try:
        enrich._http_json("https://provider/x", attempts=3)
    except urllib.error.HTTPError as exc:
        assert exc.code == 404
    else:
        raise AssertionError("a 404 must not be retried or swallowed")
    assert len(calls) == 1


def _quiet_mb(monkeypatch, answer):
    monkeypatch.setattr(enrich, "_throttle", lambda *args: None)
    monkeypatch.setattr(enrich, "_mb_get", answer)


def test_a_release_group_year_beats_the_edition_date(monkeypatch):
    _quiet_mb(monkeypatch, lambda url, attempts=3: {
        "date": "2011-05-01",
        "release-group": {"id": "rg-1", "first-release-date": "1997-03-04"},
    })
    assert enrich.mb_release_year("rel-1") == ("rg-1", 1997)


def test_a_release_without_a_group_date_falls_back_to_the_edition(monkeypatch):
    _quiet_mb(monkeypatch, lambda url, attempts=3: {
        "date": "2004", "release-group": {"id": "rg-1"},
    })
    assert enrich.mb_release_year("rel-1") == ("rg-1", 2004)


def test_a_weak_search_hit_is_not_a_year(monkeypatch):
    _quiet_mb(monkeypatch, lambda url, attempts=3: {
        "releases": [{"id": "rel-1", "score": 60}],
    })
    assert enrich.mb_search_release_year("Band", "Record") == ("", 0)


def test_a_failed_search_is_none_not_a_miss(monkeypatch):
    def boom(url, attempts=3):
        raise TimeoutError("musicbrainz is down")

    _quiet_mb(monkeypatch, boom)
    assert enrich.mb_search_release_year("Band", "Record") is None
    assert enrich.mb_search_recording_year("Band", "Song") is None


def test_a_recording_search_takes_the_earliest_official_release(monkeypatch):
    urls: list[str] = []

    def fake(url, attempts=3):
        urls.append(url)
        if "/recording?query=" in url:
            return {"recordings": [{"id": "rec-1", "score": 95}]}
        if "/recording/rec-1?" in url:
            return {"releases": [
                {"date": "2004-02-01", "status": "Official"},
                {"date": "1991", "status": "Official"},
                {"date": "1985", "status": "Bootleg"},
            ]}
        raise AssertionError(url)

    _quiet_mb(monkeypatch, fake)
    assert enrich.mb_search_recording_year("Band", "Song") == ("rec-1", 1991)
    assert len(urls) == 2


def test_a_release_search_resolves_the_name_before_the_year(monkeypatch):
    urls: list[str] = []

    def fake(url, attempts=3):
        urls.append(url)
        if "/release?query=" in url:
            return {"releases": [{"id": "rel-9", "score": 100}]}
        if "/release/rel-9?" in url:
            return {"release-group": {"id": "rg-9", "first-release-date": "1999"}}
        raise AssertionError(url)

    _quiet_mb(monkeypatch, fake)
    assert enrich.mb_search_release_year("Band", "Record") == ("rg-9", 1999)
    assert len(urls) == 2

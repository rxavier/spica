"""Pinned model revisions: manifest, atomic sync, contracts and rollback."""

from __future__ import annotations

import hashlib
import io
import json
import os
import threading

import pytest

from spica import models


@pytest.fixture(autouse=True)
def model_home(tmp_path, monkeypatch):
    """Keep the manifest, pins, revision store, history and lock in the test."""
    monkeypatch.setattr(models, "MANIFEST", tmp_path / "manifest.json")
    monkeypatch.setattr(models, "PINS", tmp_path / "model-pins.json")
    monkeypatch.setattr(models, "REVISIONS", tmp_path / "revisions")
    monkeypatch.setattr(models, "HISTORY", tmp_path / "history.jsonl")
    monkeypatch.setattr(models, "LOCK", tmp_path / ".sync.lock")
    monkeypatch.setattr(models.config, "MODELS_DIR", tmp_path)
    return tmp_path


def _manifest(home, entries: dict) -> None:
    (home / "manifest.json").write_text(json.dumps(entries))


def _serve(monkeypatch, files: dict[tuple[str, str], bytes], calls=None):
    """A fake HTTP layer: (revision, name) -> bytes."""
    def opener(url, timeout=300):
        calls.append(url) if calls is not None else None
        parts = url.split("/")
        revision, name = parts[-2], parts[-1]
        if (revision, name) not in files:
            raise FileNotFoundError(url)
        return io.BytesIO(files[(revision, name)])

    monkeypatch.setattr(models, "_open", opener)


def _sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _pin(home, kind="ranker", revision="v1", data=b"weights-v1", sha=None):
    entry = {"repo": "r/x", "revision": revision,
             "sha256": _sha(data) if sha is None else sha}
    _manifest(home, {kind: entry})
    return entry


CONFIG = b'{"vector_columns": ["v0"]}'  # what a supported ranker declares


def test_sync_downloads_the_pinned_revision_and_links_it(tmp_path, monkeypatch):
    home = tmp_path
    _pin(home)
    calls = []
    _serve(monkeypatch, {("v1", "config.json"): CONFIG,
                         ("v1", "model.safetensors"): b"weights-v1"}, calls)
    live = home / "live"
    models.sync("ranker", live, repo="r/x",
                files=("config.json", "model.safetensors"))
    assert live.is_symlink() and not os.path.isabs(os.readlink(live))
    assert (live / "config.json").read_bytes() == CONFIG
    assert (home / "revisions/ranker/v1").is_dir()
    assert len(calls) == 2

    calls.clear()
    models.sync("ranker", live, repo="r/x",
                files=("config.json", "model.safetensors"))
    assert calls == []


def test_a_failed_hash_leaves_the_live_model_untouched(tmp_path, monkeypatch):
    home = tmp_path
    live = home / "live"
    live.mkdir()
    (live / "config.json").write_bytes(CONFIG)
    (live / "model.safetensors").write_bytes(b"installed")
    _pin(home, sha="0" * 64)
    _serve(monkeypatch, {("v1", "config.json"): CONFIG,
                         ("v1", "model.safetensors"): b"weights-v1"})
    with pytest.raises(models.ModelError):
        models.sync("ranker", live, repo="r/x",
                    files=("config.json", "model.safetensors"))
    assert live.is_dir() and not live.is_symlink()
    assert (live / "model.safetensors").read_bytes() == b"installed"


def test_a_failed_download_leaves_the_live_model_untouched(tmp_path, monkeypatch):
    home = tmp_path
    live = home / "live"
    live.mkdir()
    (live / "config.json").write_bytes(CONFIG)
    (live / "model.safetensors").write_bytes(b"installed")
    _pin(home)
    _serve(monkeypatch, {("v1", "model.safetensors"): b"weights-v1"})  # config 404
    with pytest.raises(FileNotFoundError):
        models.sync("ranker", live, repo="r/x",
                    files=("config.json", "model.safetensors"))
    assert (live / "model.safetensors").read_bytes() == b"installed"
    assert not list((home / "revisions/ranker").glob(".tmp-*"))


def test_sync_adopts_an_existing_folder_with_the_same_weights(tmp_path, monkeypatch):
    home = tmp_path
    live = home / "live"
    live.mkdir()
    (live / "config.json").write_bytes(CONFIG)
    (live / "model.safetensors").write_bytes(b"weights-v1")
    _pin(home)
    calls = []
    _serve(monkeypatch, {}, calls)
    models.sync("ranker", live, repo="r/x",
                files=("config.json", "model.safetensors"))
    assert calls == []
    assert live.is_symlink()
    assert (home / "revisions/ranker/v1/model.safetensors").read_bytes() == b"weights-v1"


def test_sync_without_a_pin_keeps_the_download_if_missing(tmp_path, monkeypatch):
    home = tmp_path
    seen = {}

    def fake_fetch(directory, *, base, files, log=print):
        seen["base"] = base
        return directory

    monkeypatch.setattr(models, "_fetch", fake_fetch)
    models.sync("ranker", home / "live", repo="r/x",
                files=("config.json", "model.safetensors"))
    assert seen["base"] == "https://huggingface.co/r/x/resolve/main/"


def test_a_pinned_revision_requires_a_sha(tmp_path):
    home = tmp_path
    _manifest(home, {"ranker": {"repo": "r/x", "revision": "v1"}})
    with pytest.raises(models.ModelError):
        models.sync("ranker", home / "live", repo="r/x",
                    files=("config.json", "model.safetensors"))


def test_the_env_override_ignores_the_manifests_sha(tmp_path, monkeypatch):
    home = tmp_path
    _pin(home, revision="v1", data=b"one")
    monkeypatch.setenv("SPICA_RANKER_REVISION", "v2")
    _serve(monkeypatch, {("v2", "config.json"): CONFIG,
                         ("v2", "model.safetensors"): b"two"})
    live = home / "live"
    models.sync("ranker", live, repo="r/x",
                files=("config.json", "model.safetensors"))
    assert live.resolve().name == "v2"


def test_the_env_override_can_pin_a_sha(tmp_path, monkeypatch):
    home = tmp_path
    monkeypatch.setenv("SPICA_RANKER_REVISION", "v2")
    monkeypatch.setenv("SPICA_RANKER_SHA256", "0" * 64)
    _serve(monkeypatch, {("v2", "config.json"): CONFIG,
                         ("v2", "model.safetensors"): b"two"})
    with pytest.raises(models.ModelError):
        models.sync("ranker", home / "live", repo="r/x",
                    files=("config.json", "model.safetensors"))


def test_schemas_are_declared_or_derived():
    assert models.declared_schema("ranker", {}) == "ranker-1"
    assert models.declared_schema("tagger", {}) == "tagger-1"
    assert models.declared_schema("ranker", {"vector_columns": ["a"]}) == "ranker-2"
    assert models.declared_schema("tagger", {"vector_columns": ["a"]}) == "tagger-2"
    assert models.require_schema("ranker", {"vector_columns": ["a"]}) == "ranker-2"
    with pytest.raises(models.UnsupportedSchema):
        models.require_schema("ranker", {"schema": "ranker-9"})
    with pytest.raises(models.UnsupportedSchema):
        models.require_schema("ranker", {})  # the pre-vector contract


def test_sync_refuses_an_unsupported_contract_before_touching_the_live_model(
        tmp_path, monkeypatch):
    home = tmp_path
    live = home / "live"
    live.mkdir()
    (live / "config.json").write_bytes(CONFIG)
    (live / "model.safetensors").write_bytes(b"installed")
    _pin(home, kind="ranker", data=b"weights-v1")
    _serve(monkeypatch, {("v1", "config.json"): b'{"schema": "ranker-9"}',
                         ("v1", "model.safetensors"): b"weights-v1"})
    with pytest.raises(models.UnsupportedSchema):
        models.sync("ranker", live, repo="r/x",
                    files=("config.json", "model.safetensors"))
    assert live.is_dir() and (live / "model.safetensors").read_bytes() == b"installed"


def test_a_malformed_manifest_is_a_named_error(tmp_path):
    home = tmp_path
    (home / "manifest.json").write_text("[]")
    with pytest.raises(models.ModelError):
        models.read_manifest()


def test_concurrent_sync_downloads_once(tmp_path, monkeypatch):
    home = tmp_path
    _pin(home)
    calls = []
    _serve(monkeypatch, {("v1", "config.json"): CONFIG,
                         ("v1", "model.safetensors"): b"weights-v1"}, calls)
    live = home / "live"
    errors = []

    def run():
        try:
            models.sync("ranker", live, repo="r/x",
                        files=("config.json", "model.safetensors"))
        except Exception as exc:  # noqa: BLE001
            errors.append(exc)

    threads = [threading.Thread(target=run) for _ in range(2)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    assert errors == []
    assert len(calls) == 2  # the first thread downloaded; the second found it
    assert (live / "model.safetensors").read_bytes() == b"weights-v1"


def test_rollback_pins_the_previous_revision_with_its_own_sha(tmp_path, monkeypatch):
    home = tmp_path
    sha1, sha2 = _sha(b"one"), _sha(b"two")
    _manifest(home, {"ranker": {"repo": "r/x", "revision": "v1", "sha256": sha1}})
    _serve(monkeypatch, {
        ("v1", "config.json"): CONFIG, ("v1", "model.safetensors"): b"one",
        ("v2", "config.json"): CONFIG, ("v2", "model.safetensors"): b"two",
    })
    live = home / "ranker"
    models.sync("ranker", live, repo="r/x",
                files=("config.json", "model.safetensors"))
    _manifest(home, {"ranker": {"repo": "r/x", "revision": "v2", "sha256": sha2}})
    models.sync("ranker", live, repo="r/x",
                files=("config.json", "model.safetensors"))
    assert live.resolve().name == "v2"

    models.rollback("ranker")
    entry = models.entry("ranker")
    assert entry["revision"] == "v1"
    assert entry["sha256"] == sha1
    assert live.resolve().name == "v1"


def test_rollback_refuses_under_an_env_override(tmp_path, monkeypatch):
    home = tmp_path
    _pin(home)
    monkeypatch.setenv("SPICA_RANKER_REVISION", "v2")
    with pytest.raises(models.ModelError):
        models.rollback("ranker")

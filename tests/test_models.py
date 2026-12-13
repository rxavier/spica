"""Pinned model revisions: manifest, atomic sync, contracts and rollback."""

from __future__ import annotations

import hashlib
import io
import json

import pytest

from spica import models


@pytest.fixture(autouse=True)
def model_home(tmp_path, monkeypatch):
    """Keep the manifest, revision store, history and lock inside the test."""
    monkeypatch.setattr(models, "MANIFEST", tmp_path / "manifest.json")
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


def _weights(name="weights-v1"):
    return name.encode()


def test_sync_downloads_the_pinned_revision_and_links_it(tmp_path, monkeypatch):
    home = tmp_path
    sha = hashlib.sha256(_weights()).hexdigest()
    _manifest(home, {"ranker": {"repo": "r/x", "revision": "v1", "sha256": sha}})
    calls = []
    _serve(monkeypatch, {("v1", "config.json"): b"{}",
                         ("v1", "model.safetensors"): _weights()}, calls)

    live = home / "live"
    models.sync("ranker", live, repo="r/x",
                files=("config.json", "model.safetensors"))
    assert live.is_symlink()
    assert (live / "config.json").read_bytes() == b"{}"
    assert (home / "revisions/ranker/v1").is_dir()
    assert len(calls) == 2

    calls.clear()
    models.sync("ranker", live, repo="r/x",
                files=("config.json", "model.safetensors"))
    assert calls == []  # already downloaded: no network


def test_sync_refuses_a_hash_mismatch(tmp_path, monkeypatch):
    home = tmp_path
    _manifest(home, {"ranker": {"repo": "r/x", "revision": "v1",
                                "sha256": "0" * 64}})
    _serve(monkeypatch, {("v1", "config.json"): b"{}",
                         ("v1", "model.safetensors"): _weights()})
    with pytest.raises(models.ModelError):
        models.sync("ranker", home / "live", repo="r/x",
                    files=("config.json", "model.safetensors"))
    assert not (home / "live").exists()


def test_sync_adopts_an_existing_folder_with_the_same_weights(tmp_path, monkeypatch):
    home = tmp_path
    live = home / "live"
    live.mkdir()
    (live / "config.json").write_text("{}")
    (live / "model.safetensors").write_bytes(_weights())
    _manifest(home, {"ranker": {
        "repo": "r/x", "revision": "v1",
        "sha256": hashlib.sha256(_weights()).hexdigest()}})
    calls = []
    _serve(monkeypatch, {}, calls)

    models.sync("ranker", live, repo="r/x",
                files=("config.json", "model.safetensors"))
    assert calls == []  # adopted, not downloaded
    assert live.is_symlink()
    assert (home / "revisions/ranker/v1/model.safetensors").read_bytes() == _weights()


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


def test_revision_env_overrides_the_manifest(tmp_path, monkeypatch):
    home = tmp_path
    _manifest(home, {"tagger": {"repo": "r/x", "revision": "v1"}})
    assert models.revision("tagger") == "v1"
    monkeypatch.setenv("SPICA_TAGGER_REVISION", "v2")
    assert models.revision("tagger") == "v2"


def test_schemas_are_declared_or_derived():
    assert models.declared_schema("ranker", {}) == "ranker-1"
    assert models.declared_schema("tagger", {}) == "tagger-1"
    assert models.declared_schema("tagger", {"vector_columns": ["a"]}) == "tagger-2"
    assert models.declared_schema("tagger", {"schema": "tagger-2"}) == "tagger-2"
    assert models.require_schema("tagger", {"vector_columns": ["a"]}) == "tagger-2"
    with pytest.raises(models.UnsupportedSchema):
        models.require_schema("ranker", {"schema": "ranker-9"})


def test_rollback_pins_the_previous_revision(tmp_path, monkeypatch):
    home = tmp_path
    sha1 = hashlib.sha256(_weights("one")).hexdigest()
    sha2 = hashlib.sha256(_weights("two")).hexdigest()
    _manifest(home, {"ranker": {"repo": "r/x", "revision": "v1", "sha256": sha1}})
    _serve(monkeypatch, {
        ("v1", "config.json"): b"{}", ("v1", "model.safetensors"): _weights("one"),
        ("v2", "config.json"): b"{}", ("v2", "model.safetensors"): _weights("two"),
    })
    live = home / "ranker"
    models.sync("ranker", live, repo="r/x",
                files=("config.json", "model.safetensors"))
    _manifest(home, {"ranker": {"repo": "r/x", "revision": "v2", "sha256": sha2}})
    models.sync("ranker", live, repo="r/x",
                files=("config.json", "model.safetensors"))
    assert live.resolve().name == "v2"

    models.rollback("ranker")
    assert models.revision("ranker") == "v1"
    assert live.resolve().name == "v1"

"""Pinned model revisions: manifest, atomic sync, contract, status and rollback.

A deployment is a set, not a directory someone copied: the app version, the
ranker and the tagger. This module makes that set explicit.

``state/models/manifest.json`` pins each model to a repository and revision::

    {
      "ranker": {"repo": "rxavier/spica-ranker", "revision": "94efd238",
                 "sha256": "8bd8f3f7..."},
      "tagger": {"repo": "rxavier/spica-tagger", "revision": "df324b5f"}
    }

``SPICA_RANKER_REVISION`` / ``SPICA_TAGGER_REVISION`` override a pin without
editing the file (a release can carry its own model set).

``sync`` downloads the pinned revision into ``models/revisions/<kind>/<revision>``,
verifies the weights hash, and points ``models/<kind>`` at it with an atomic
symlink swap. The previous revision stays on disk, so a rollback is a pin change,
not a copy. Without a manifest entry the old behaviour remains: download the
published files only when missing.

Every artifact declares a contract (``"schema": "tagger-2"``). Artifacts published
before the field existed are derived from their shape. ``require_schema`` refuses an
artifact the running code does not know, at load time, with both sides named --
instead of failing halfway through a worker job.

``python -m spica.models status|sync|rollback <kind>`` is the operator surface.
"""

from __future__ import annotations

import argparse
import fcntl
import hashlib
import json
import os
import shutil
import sys
import time
import urllib.request
from pathlib import Path

from . import config
from .checkpoint import fetch as _fetch

MANIFEST = config.MODELS_DIR / "manifest.json"
REVISIONS = config.MODELS_DIR / "revisions"
HISTORY = config.MODELS_DIR / "history.jsonl"
LOCK = config.MODELS_DIR / ".sync.lock"
WEIGHTS = "model.safetensors"

# What this build can load. A future artifact that declares anything else is
# refused where it is loaded, not where its first tensor is read.
SUPPORTED = {
    "ranker": {"ranker-1"},
    "tagger": {"tagger-1", "tagger-2"},
}


class ModelError(RuntimeError):
    """The model set cannot be resolved or loaded."""


class UnsupportedSchema(ModelError):
    """The artifact declares a contract this build does not know."""


# ------------------------------------------------------------------ manifest


def read_manifest(path: str | Path | None = None) -> dict:
    path = Path(path or MANIFEST)
    try:
        return json.loads(path.read_text())
    except FileNotFoundError:
        return {}


def entry(kind: str, path: str | Path | None = None) -> dict:
    return dict(read_manifest(path).get(kind) or {})


def revision(kind: str, path: str | Path | None = None) -> str | None:
    """The pinned revision, with the environment override winning."""
    override = os.environ.get(f"SPICA_{kind.upper()}_REVISION")
    if override:
        return override
    value = entry(kind, path).get("revision")
    return str(value) if value else None


def _write_manifest(data: dict, path: str | Path | None = None) -> None:
    path = Path(path or MANIFEST)
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(json.dumps(data, indent=1, sort_keys=True) + "\n")
    os.replace(tmp, path)


# -------------------------------------------------------------------- schema


def declared_schema(kind: str, config: dict) -> str:
    """The contract an artifact config declares, or the one its shape implies.

    Artifacts published before ``schema`` existed are the current contract of
    their day: a ranker without the key is ``ranker-1``; a tagger is ``tagger-2``
    exactly when it carries the vector block.
    """
    explicit = config.get("schema")
    if explicit:
        return str(explicit)
    if kind == "tagger" and config.get("vector_columns"):
        return "tagger-2"
    return f"{kind}-1"


def require_schema(kind: str, config: dict) -> str:
    schema = declared_schema(kind, config)
    if schema not in SUPPORTED.get(kind, set()):
        raise UnsupportedSchema(
            f"{kind} artifact declares {schema!r}; this build supports "
            f"{sorted(SUPPORTED.get(kind, set()))}. Update the app or pin an "
            f"older model revision.")
    return schema


def schema_of_directory(kind: str, directory: str | Path) -> str:
    config_path = Path(directory) / "config.json"
    try:
        return declared_schema(kind, json.loads(config_path.read_text()))
    except FileNotFoundError as exc:
        raise ModelError(f"{config_path} is missing") from exc


# ----------------------------------------------------------------------- sync


def _url(repo: str, revision: str, name: str) -> str:
    return f"https://huggingface.co/{repo}/resolve/{revision}/{name}"


def _open(url: str, timeout: float = 300):
    return urllib.request.urlopen(url, timeout=timeout)


def _sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for block in iter(lambda: handle.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def _history(kind: str, revision: str | None, repo: str | None,
             sha256: str | None) -> None:
    HISTORY.parent.mkdir(parents=True, exist_ok=True)
    with open(HISTORY, "a") as handle:
        handle.write(json.dumps({"at": int(time.time()), "kind": kind,
                                 "revision": revision, "repo": repo,
                                 "sha256": sha256}) + "\n")


def _link(directory: Path, target: Path) -> None:
    """Point ``directory`` at ``target`` atomically."""
    tmp = directory.with_name(f".{directory.name}.tmp-{os.getpid()}")
    if tmp.is_symlink() or tmp.exists():
        tmp.unlink()
    tmp.symlink_to(target)
    os.replace(tmp, directory)


def _adopt_legacy(directory: Path, target: Path, *, matches: bool) -> Path:
    """Move a real model directory into the revision store.

    When the folder already is the pinned revision (same weights hash) it becomes
    that revision and nothing is downloaded. Otherwise it is archived under a
    timestamp, so a rollback still has something to point at and a half-copied
    folder can never masquerade as the pinned revision.
    """
    if matches and not target.exists():
        directory.rename(target)
        return target
    archive = target.with_name(f"legacy-{int(time.time())}")
    directory.rename(archive)
    return archive


def sync(kind: str, directory: str | Path, *, repo: str, files,
         sha256: str | None = None, log=print,
         manifest_path: str | Path | None = None) -> Path:
    """Make ``directory`` the pinned revision of ``kind``. Returns the path."""
    directory = Path(directory)
    entry_ = entry(kind, manifest_path)
    revision_ = revision(kind, manifest_path) or entry_.get("revision")
    repo = entry_.get("repo") or repo
    sha = (entry_.get("sha256") if entry_ else None) or sha256

    if not revision_:
        # No pin: the pre-manifest behaviour, byte for byte.
        return _fetch(directory, base=f"https://huggingface.co/{repo}/resolve/main/",
                      files=files, log=log)

    directory.parent.mkdir(parents=True, exist_ok=True)
    (REVISIONS / kind).mkdir(parents=True, exist_ok=True)
    with open(LOCK, "w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        target = REVISIONS / kind / str(revision_)

        if directory.exists() and not directory.is_symlink():
            matches = bool(sha) and (directory / WEIGHTS).is_file() and \
                _sha256(directory / WEIGHTS) == sha
            _adopt_legacy(directory, target, matches=matches)

        if not target.is_dir() or any(not (target / name).is_file() for name in files):
            staging = REVISIONS / kind / f".tmp-{revision_}-{os.getpid()}"
            shutil.rmtree(staging, ignore_errors=True)
            staging.mkdir(parents=True)
            for name in files:
                log(f"{kind}: downloading {name} at {revision_}")
                part = staging / (name + ".part")
                with _open(_url(repo, str(revision_), name)) as source, \
                        open(part, "wb") as sink:
                    shutil.copyfileobj(source, sink)
                os.replace(part, staging / name)
            if sha:
                got = _sha256(staging / WEIGHTS)
                if got != sha:
                    shutil.rmtree(staging, ignore_errors=True)
                    raise ModelError(
                        f"{kind} {revision_}: model.safetensors sha256 {got} does "
                        f"not match the manifest's {sha}")
            if target.exists():
                shutil.rmtree(target)
            os.replace(staging, target)

        if directory.is_symlink():
            if directory.resolve() != target.resolve():
                _link(directory, target)
        elif directory.exists():
            # adopted above; only reachable when the hashes disagreed
            _link(directory, target)
        else:
            _link(directory, target)
        _history(kind, str(revision_), repo, sha)
    return directory


# ----------------------------------------------------------- status/rollback


def current(kind: str) -> Path:
    return Path(config.MODELS_DIR) / kind


def _previous(kind: str) -> dict | None:
    """The revision before the current one in the history, distinct by revision."""
    try:
        rows = [json.loads(line) for line in HISTORY.read_text().splitlines() if line]
    except FileNotFoundError:
        return None
    rows = [r for r in rows if r.get("kind") == kind and r.get("revision")]
    if not rows:
        return None
    latest = rows[-1]["revision"]
    for row in reversed(rows[:-1]):
        if row["revision"] != latest:
            return row
    return None


def rollback(kind: str, log=print) -> Path | None:
    previous = _previous(kind)
    if previous is None:
        raise ModelError(f"no earlier {kind} revision in {HISTORY}")
    data = read_manifest()
    data.setdefault(kind, {})
    data[kind].update({"repo": previous.get("repo") or data[kind].get("repo"),
                       "revision": previous["revision"]})
    if previous.get("sha256"):
        data[kind]["sha256"] = previous["sha256"]
    _write_manifest(data)
    log(f"{kind}: pinned back to {previous['revision']}")
    return sync(kind, current(kind), repo=data[kind].get("repo", ""),
                files=_files(kind), log=log)


def _files(kind: str):
    from . import ranker, tagger
    return ranker.WEIGHTS_FILES if kind == "ranker" else tagger.FILES


def status() -> list[dict]:
    """What is pinned, what is on disk, and how much the caches cover."""
    out = []
    for kind in ("ranker", "tagger"):
        pinned = revision(kind)
        directory = current(kind)
        link = None
        if directory.is_symlink():
            link = str(directory.resolve())
        item = {"kind": kind, "revision": pinned, "path": str(directory),
                "link": link, "schema": None, "model_id": None,
                "coverage": None}
        try:
            item["schema"] = schema_of_directory(kind, directory)
            from . import ranker, tagger
            module = ranker if kind == "ranker" else tagger
            item["model_id"] = module.model_id(directory)
        except Exception as exc:  # noqa: BLE001 - status must not raise
            item["error"] = str(exc)
        out.append(item)
    return out


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="python -m spica.models")
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("status", help="pinned revisions, local paths and coverage")
    sub.add_parser("sync", help="download and swap to the pinned revisions")
    rollback_parser = sub.add_parser("rollback", help="pin the previous revision")
    rollback_parser.add_argument("kind", choices=("ranker", "tagger"))
    args = parser.parse_args(argv)

    if args.command == "status":
        for item in status():
            print(json.dumps(item, indent=1))
        return 0
    if args.command == "sync":
        from . import ranker, tagger
        sync("ranker", config.RANKER_DIR, repo=ranker.BASE_REPO,
             files=ranker.WEIGHTS_FILES)
        sync("tagger", config.TAGGER_DIR, repo=tagger.BASE_REPO,
             files=tagger.FILES)
        return 0
    rollback(args.kind)
    return 0


if __name__ == "__main__":
    sys.exit(main())

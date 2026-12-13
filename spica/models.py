"""Pinned model revisions: manifest, atomic sync, contract, status and rollback.

A deployment is a set, not a directory someone copied: the app version, the
ranker and the tagger. This module makes that set explicit.

The image ships ``spica/model-pins.json`` with the revisions this release was
tested against. ``state/models/manifest.json`` overrides it per deployment, and
``SPICA_RANKER_REVISION`` / ``SPICA_TAGGER_REVISION`` override a pin for a single
run (with an optional ``SPICA_<KIND>_SHA256``).

``sync`` downloads the pinned revision into ``models/revisions/<kind>/<revision>``,
verifies the weights hash and the artifact's contract, and points ``models/<kind>``
at it with an atomic symlink swap. The old revision stays on disk and the live
model is never moved until its replacement is verified, so a failed update leaves
the previous model serving. Without a pin the old behaviour remains: download the
published files only when missing, now under the same lock.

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
from contextlib import contextmanager
from pathlib import Path

from . import config
from .checkpoint import fetch as _fetch

MANIFEST = config.MODELS_DIR / "manifest.json"
PINS = Path(__file__).with_name("model-pins.json")
REVISIONS = config.MODELS_DIR / "revisions"
HISTORY = config.MODELS_DIR / "history.jsonl"
LOCK = config.MODELS_DIR / ".sync.lock"
WEIGHTS = "model.safetensors"

# What this build can load. A future artifact that declares anything else is
# refused where it is loaded, instead of failing halfway through a job.
SUPPORTED = {
    "ranker": {"ranker-2"},
    "tagger": {"tagger-1", "tagger-2"},
}


class ModelError(RuntimeError):
    """The model set cannot be resolved or loaded."""


class UnsupportedSchema(ModelError):
    """The artifact declares a contract this build does not know."""


# ------------------------------------------------------------------ manifest


def _read_json(path: Path) -> dict:
    try:
        data = json.loads(path.read_text())
    except OSError as exc:
        raise ModelError(f"{path}: {exc}") from exc
    except json.JSONDecodeError as exc:
        raise ModelError(f"{path}: {exc}") from exc
    if not isinstance(data, dict):
        raise ModelError(f"{path}: expected an object of model pins")
    for kind, value in data.items():
        if not isinstance(value, dict):
            raise ModelError(f"{path}: {kind} must be an object")
        revision = value.get("revision")
        if revision is not None and not isinstance(revision, str):
            raise ModelError(f"{path}: {kind}.revision must be a string")
    return data


def read_manifest(path: str | Path | None = None) -> dict:
    """The deployment's pins, else the ones the image was built with."""
    path = Path(path or MANIFEST)
    if path.is_file():
        return _read_json(path)
    if path == Path(MANIFEST) and PINS.is_file():
        return _read_json(PINS)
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

    Artifacts published before ``schema`` existed are the contract of their day:
    a ranker or a tagger without the vector block is ``...-1``.
    """
    explicit = config.get("schema")
    if explicit:
        return str(explicit)
    if config.get("vector_columns"):
        return f"{kind}-2"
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
    except json.JSONDecodeError as exc:
        raise ModelError(f"{config_path}: {exc}") from exc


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


def _history(kind: str, revision: str | None = None, repo: str | None = None,
             sha256: str | None = None, archived: str | None = None) -> None:
    HISTORY.parent.mkdir(parents=True, exist_ok=True)
    row = {"at": int(time.time()), "kind": kind, "revision": revision,
           "repo": repo, "sha256": sha256}
    if archived:
        row["archived"] = archived
    with open(HISTORY, "a") as handle:
        handle.write(json.dumps(row) + "\n")


@contextmanager
def _locked(log=print, timeout: float = 600.0):
    """One sync at a time. Bounded, and loud about waiting."""
    LOCK.parent.mkdir(parents=True, exist_ok=True)
    handle = open(LOCK, "w")
    deadline = time.time() + timeout
    waited = False
    try:
        while True:
            try:
                fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.time() > deadline:
                    raise ModelError(
                        f"timed out after {timeout:.0f}s waiting for the model "
                        f"sync lock") from None
                if not waited:
                    log("models: waiting for another sync to finish")
                    waited = True
                time.sleep(0.5)
        yield
    finally:
        fcntl.flock(handle, fcntl.LOCK_UN)
        handle.close()


def _files_ready(target: Path, files) -> bool:
    return target.is_dir() and all((target / name).is_file() for name in files)


def _revision_ready(target: Path, files, sha: str | None) -> bool:
    """The revision is on disk and its weights match the pin."""
    if not _files_ready(target, files):
        return False
    return not sha or _sha256(target / WEIGHTS) == sha


def _stance(target: Path, files, sha: str | None, repo: str, log=print) -> None:
    """Download the pinned revision into the revision store and verify it."""
    staging = REVISIONS / target.parent.name / f".tmp-{target.name}-{os.getpid()}"
    shutil.rmtree(staging, ignore_errors=True)
    staging.mkdir(parents=True)
    try:
        for name in files:
            log(f"{target.parent.name}: downloading {name} at {target.name}")
            part = staging / (name + ".part")
            with _open(_url(repo, target.name, name)) as source, \
                    open(part, "wb") as sink:
                shutil.copyfileobj(source, sink)
            os.replace(part, staging / name)
        if sha:
            got = _sha256(staging / WEIGHTS)
            if got != sha:
                raise ModelError(
                    f"{target.parent.name} {target.name}: model.safetensors sha256 "
                    f"{got} does not match the pin's {sha}")
        schema_of_directory(target.parent.name, staging)
        if target.exists():
            shutil.rmtree(target)
        os.replace(staging, target)
    except BaseException:
        shutil.rmtree(staging, ignore_errors=True)
        raise


def _link(directory: Path, target: Path) -> None:
    """Point ``directory`` at ``target`` atomically, with a relative link."""
    tmp = directory.with_name(f".{directory.name}.tmp-{os.getpid()}")
    if tmp.is_symlink() or tmp.exists():
        tmp.unlink()
    tmp.symlink_to(os.path.relpath(target, directory.parent))
    os.replace(tmp, directory)


def _archive(directory: Path) -> Path:
    """Move a live model folder aside; the caller has already replaced it."""
    archive = directory.with_name(f"legacy-{int(time.time())}")
    directory.rename(archive)
    return archive


def sync(kind: str, directory: str | Path, *, repo: str, files,
         sha256: str | None = None, log=print,
         manifest_path: str | Path | None = None) -> Path:
    """Make ``directory`` the pinned revision of ``kind``. Returns the path."""
    if kind not in SUPPORTED:
        raise ModelError(f"unknown model kind {kind!r}; expected {sorted(SUPPORTED)}")
    directory = Path(directory)
    entry_ = entry(kind, manifest_path)
    repo = entry_.get("repo") or repo
    override = os.environ.get(f"SPICA_{kind.upper()}_REVISION")
    if override:
        revision_ = override
        # An ad-hoc revision cannot borrow the manifest's hash: that hash is for
        # a different artifact. An explicit SPICA_<KIND>_SHA256 still verifies.
        sha = os.environ.get(f"SPICA_{kind.upper()}_SHA256") or None
    else:
        revision_ = entry_.get("revision") or None
        sha = entry_.get("sha256") or None
        if revision_ and not sha:
            raise ModelError(
                f"{kind} revision {revision_} is pinned without a sha256; the "
                f"weights cannot be verified")

    with _locked(log):
        if not revision_:
            # No pin: the pre-manifest behaviour, under the same lock.
            return _fetch(
                directory, base=f"https://huggingface.co/{repo}/resolve/main/",
                files=files, log=log)

        directory.parent.mkdir(parents=True, exist_ok=True)
        target = REVISIONS / kind / str(revision_)
        target.parent.mkdir(parents=True, exist_ok=True)

        ready = _revision_ready(target, files, sha)
        if not ready and target.exists():
            shutil.rmtree(target)  # wrong bytes for this pin
        if not ready:
            live_matches = (sha and directory.is_dir()
                            and not directory.is_symlink()
                            and (directory / WEIGHTS).is_file()
                            and _sha256(directory / WEIGHTS) == sha)
            if live_matches:
                # The contract is checked before the live folder moves.
                require_schema(kind, json.loads((directory / "config.json").read_text()))
                directory.rename(target)
                log(f"{kind}: adopted the installed revision {revision_}")
            else:
                _stance(target, files, sha, repo, log=log)
        # The contract is checked before anything live is touched.
        require_schema(kind, json.loads((target / "config.json").read_text()))

        if directory.exists() and not directory.is_symlink():
            archive = _archive(directory)
            _history(kind, archived=str(archive))
            log(f"{kind}: moved the previous folder to {archive}")
        if not directory.is_symlink() or directory.resolve() != target.resolve():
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
    if kind not in SUPPORTED:
        raise ModelError(f"unknown model kind {kind!r}")
    if os.environ.get(f"SPICA_{kind.upper()}_REVISION"):
        raise ModelError(
            f"SPICA_{kind.upper()}_REVISION is set; it wins over the manifest, so a "
            f"rollback would be ignored. Unset it and pin in the manifest instead.")
    previous = _previous(kind)
    if previous is None:
        raise ModelError(f"no earlier {kind} revision in {HISTORY}")
    data = read_manifest()
    data.setdefault(kind, {})
    data[kind].update({"repo": previous.get("repo") or data[kind].get("repo"),
                       "revision": previous["revision"]})
    sha = previous.get("sha256")
    if not sha:
        # Older history rows did not record it; the revision is usually on disk.
        target = REVISIONS / kind / str(previous["revision"])
        if not (target / WEIGHTS).is_file():
            raise ModelError(
                f"the {kind} revision {previous['revision']} has no recorded sha256 "
                f"and is not on disk; pin it manually")
        sha = _sha256(target / WEIGHTS)
    data[kind]["sha256"] = sha
    log(f"{kind}: pinning back to {previous['revision']}")
    # Sync against a candidate manifest first: a failed sync must not leave the
    # deployment pinned to something that is not installed.
    candidate = MANIFEST.with_name(MANIFEST.name + ".rollback")
    candidate.parent.mkdir(parents=True, exist_ok=True)
    candidate.write_text(json.dumps(data, indent=1, sort_keys=True) + "\n")
    try:
        sync(kind, current(kind), repo=data[kind].get("repo", ""),
             files=_files(kind), log=log, manifest_path=candidate)
    finally:
        candidate.unlink(missing_ok=True)
    _write_manifest(data)
    return current(kind)


def _files(kind: str):
    from . import ranker, tagger
    return ranker.WEIGHTS_FILES if kind == "ranker" else tagger.FILES


def status() -> list[dict]:
    """What is pinned, what is on disk, and the contract actually installed."""
    out = []
    for kind in ("ranker", "tagger"):
        directory = current(kind)
        item = {"kind": kind, "revision": revision(kind),
                "path": str(directory), "link": None, "schema": None,
                "model_id": None, "link_matches_pin": None}
        if directory.is_symlink():
            item["link"] = str(directory.resolve())
            item["link_matches_pin"] = (item["revision"] is not None
                                        and Path(item["link"]).name == item["revision"])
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
    sub.add_parser("status", help="pinned revisions, local paths and contracts")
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

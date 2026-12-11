"""The AcousticBrainz extractor: locate, run and flatten it.

Two binaries are supported, both built from the same Essentia commit and the
same libav/fftw/taglib pins, so they agree within the extractor's own run-to-run
noise (the extractor is not bit-deterministic: two runs of one binary differ,
which ``tools.compare_extractor`` accounts for):

- the x86_64/i686 binary AcousticBrainz published for v2.1_beta2, fetched and
  SHA-1 verified on first use (the fallback for source checkouts);
- a local static build of that commit with Spica's decode-once patch, baked
  into the worker image by ``deploy/extractor`` (x86_64 only).

AcousticBrainz published no arm64 binary. There, analysis stays off rather than
queueing a job that can only fail; see :func:`available`.

The output has 443 numeric scalar leaves, including all 377 columns the ranker
selects, and the vector means behind them (``barkbands``, ``melbands``, ``mfcc``,
``gfcc``, ``erbbands``): :func:`flatten_vectors` keeps the 133 the model reads.
The extractor also reports an audio md5 and a replay gain in
``metadata.audio_properties``.
"""

from __future__ import annotations

import hashlib
import json
import os
import platform
import shutil
import subprocess
import tarfile
import urllib.request
from pathlib import Path

import numpy as np

EXTRACTOR_VERSION = "music 1.0"
ESSENTIA_VERSION = "2.1-beta2"
BASE = "https://data.metabrainz.org/pub/musicbrainz/acousticbrainz/extractors/"

ARCHIVES = {
    "x86_64": ("essentia-extractor-v2.1_beta2-linux-x86_64.tar.gz",
               "2413b637c49421fbb417db8987dc4badac443dab"),
    "amd64": ("essentia-extractor-v2.1_beta2-linux-x86_64.tar.gz",
              "2413b637c49421fbb417db8987dc4badac443dab"),
    "i686": ("essentia-extractor-v2.1_beta2-linux-i686.tar.gz",
             "0239c6af06cac710eb41ab22a3295f7ca7de6f2b"),
    "i386": ("essentia-extractor-v2.1_beta2-linux-i686.tar.gz",
             "0239c6af06cac710eb41ab22a3295f7ca7de6f2b"),
}

BINARY = "streaming_extractor_music"


class ExtractorError(RuntimeError):
    """The extractor is missing, failed, or is not the release Spica expects."""


class SilentAudioError(ExtractorError):
    """The extractor found no usable audio (its exit-4/exit-5 path).

    This is a property of the file, not a transient failure: the backfill should
    record it and stop retrying that track.
    """


def _download(url: str, target: Path, timeout: float = 120.0) -> None:
    if target.exists():
        return
    target.parent.mkdir(parents=True, exist_ok=True)
    part = target.with_name(target.name + ".part")
    with urllib.request.urlopen(url, timeout=timeout) as source, open(part, "wb") as sink:
        shutil.copyfileobj(source, sink)
    os.replace(part, target)


def _sha1(path: Path) -> str:
    digest = hashlib.sha1()
    with open(path, "rb") as handle:
        for block in iter(lambda: handle.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def _machine() -> str:
    machine = platform.machine().lower()
    if machine not in ARCHIVES:
        raise ExtractorError(
            f"AcousticBrainz publishes no extractor for {machine or 'this platform'}"
            "; analysis needs x86_64 or i686")
    return machine


def available(*, override: str | Path = "",
              bundled: str | Path | None = None) -> bool:
    """Whether this host can obtain an extractor without a platform error.

    An explicit ``SPICA_EXTRACTOR`` must point at an existing file, a bundled
    binary is enough, and otherwise the published archive has to exist for this
    machine. arm64 answers False: there is nothing to fetch, so the backfill stays
    off instead of queueing a job that cannot run.
    """
    if str(override or "").strip():
        return Path(override).is_file()
    if bundled is not None and Path(bundled).is_file():
        return True
    return platform.machine().lower() in ARCHIVES


def fetch(directory: str | Path, log=print) -> Path:
    """The extractor binary, downloaded and SHA-1 verified on first use."""
    directory = Path(directory)
    binary = directory / BINARY
    if binary.exists():
        return binary
    machine = _machine()
    name, expected = ARCHIVES[machine]
    archive = directory / name
    log(f"extractor: downloading {name}")
    _download(BASE + name, archive)
    actual = _sha1(archive)
    if actual != expected:
        archive.unlink(missing_ok=True)
        raise ExtractorError(f"{name}: sha1 {actual}, expected {expected}")
    with tarfile.open(archive) as tar:
        tar.extractall(directory, filter="data")
    archive.unlink(missing_ok=True)
    binary.chmod(0o755)
    if not binary.exists():
        raise ExtractorError(f"{name} did not contain {BINARY}")
    return binary


def check_version(doc: dict) -> None:
    version = (doc.get("metadata") or {}).get("version") or {}
    extractor = version.get("extractor")
    essentia = str(version.get("essentia") or "")
    if extractor != EXTRACTOR_VERSION or not essentia.startswith("2.1"):
        raise ExtractorError(
            f"extractor reports {extractor!r} / essentia {essentia!r}; "
            f"expected {EXTRACTOR_VERSION!r} / {ESSENTIA_VERSION}")


def run(binary: str | Path, audio: str | Path, output: str | Path,
        timeout: float = 900.0) -> dict:
    """Run one track and return the parsed JSON."""
    proc = subprocess.run([str(binary), str(audio), str(output)],
                          capture_output=True, timeout=timeout, check=False)
    if proc.returncode != 0 or not Path(output).is_file():
        tail = (proc.stderr or proc.stdout or b"").decode("utf-8", "replace")[-400:]
        detail = f"extractor exited {proc.returncode}: {tail.strip()}"
        if proc.returncode in (4, 5) or "completely silent" in tail:
            raise SilentAudioError(detail)
        raise ExtractorError(detail)
    doc = json.loads(Path(output).read_text())
    check_version(doc)
    return doc


def _name(path: str) -> str:
    return "ll_" + path.lstrip(".").replace(".", "_")


def flatten(doc: dict) -> tuple[list[str], np.ndarray]:
    """The 443 scalar leaves, in a stable order, under the model's names."""
    scalars: dict[str, float] = {}

    def walk(node, path: str) -> None:
        if isinstance(node, dict):
            for key, value in node.items():
                walk(value, f"{path}.{key}")
        elif isinstance(node, bool):
            return
        elif isinstance(node, (int, float)):
            scalars[_name(path)] = float(node)

    walk(doc, "")
    names = sorted(scalars)
    if len(set(names)) != len(names):
        raise ExtractorError("the extractor output has colliding descriptor names")
    return names, np.array([scalars[n] for n in names], dtype=np.float32)


# The vector block the ranker can consume: group -> length. Names are
# "<group>_<index:02d>", the same names the model config carries in
# vector_columns, so nothing has to be renamed between store and model.
VECTOR_GROUPS = (("mfcc", 13), ("gfcc", 13), ("barkbands", 27),
                 ("erbbands", 40), ("melbands", 40))


def vector_names() -> list[str]:
    return [f"{group}_{i:02d}" for group, n in VECTOR_GROUPS for i in range(n)]


def flatten_vectors(doc: dict) -> tuple[list[str], np.ndarray]:
    """The vector means, in the model's order and names.

    These are the descriptors the scalar flattening drops: Essentia emits them as
    arrays, and using the whole array is what the ``--use-vectors`` model reads.
    A missing or short array is a hard error: a silent zero block would be a
    different input from the one the model was trained on.
    """
    low = doc.get("lowlevel") or {}
    values: list[float] = []
    names: list[str] = []
    for group, length in VECTOR_GROUPS:
        node = low.get(group) or {}
        arr = node.get("mean")
        if not isinstance(arr, list) or len(arr) != length:
            got = f"{len(arr)} values" if isinstance(arr, list) else type(arr).__name__
            raise ExtractorError(
                f"expected lowlevel.{group}.mean with {length} values, got {got}")
        for i, v in enumerate(arr):
            names.append(f"{group}_{i:02d}")
            values.append(float(v))
    return names, np.asarray(values, dtype=np.float32)


def audio_md5(doc: dict) -> str:
    return str(((doc.get("metadata") or {}).get("audio_properties") or {})
               .get("md5_encoded") or "")


def replay_gain(doc: dict) -> float | None:
    value = ((doc.get("metadata") or {}).get("audio_properties") or {}).get("replay_gain")
    return float(value) if isinstance(value, (int, float)) else None

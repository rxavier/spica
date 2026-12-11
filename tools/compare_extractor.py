"""Compare two extractor binaries on the same audio, scalar by scalar.

The worker image carries a locally built `streaming_extractor_music` with a
decode-once patch; the published AcousticBrainz binary is the fallback. This is
the check that they still agree on the 443 numeric leaves the model uses.

    uv run python -m tools.compare_extractor \\
        /opt/spica-extractor/streaming_extractor_music \\
        /tmp/published/streaming_extractor_music \\
        tests/fixtures/*.flac

Both the scalar leaves and the vector means the ranker reads are compared: the
model depends on the vectors reproducing as well as the scalars, so a binary that
agrees on 443 numbers but drifts on `mfcc`/band means is a regression.

The extractor is not bit-deterministic: two runs of the *same* binary differ, with
a few percent on some descriptors. So each binary runs ``--runs`` times (5 by
default), the per-scalar medians are compared, and a difference only counts when
the two observed ranges do **not** overlap and the median delta beats a noise floor
(``--tolerance`` relative, 5% by default, with an absolute ``--epsilon`` floor for
near-zero descriptors). That gate catches a changed patch or a different build
while accepting the same binary's own noise.

Exits non-zero when a scalar exists in one output and not the other, or when a
shared scalar passes that gate.
"""

from __future__ import annotations

import argparse
import json
import tempfile
from pathlib import Path

import numpy as np

from spica_analyzer import extractor

DEFAULT_RUNS = 5
DEFAULT_TOLERANCE = 0.05
DEFAULT_EPSILON = 1e-3


def _summary(samples: np.ndarray):
    """Per-scalar median and observed low/high across the runs."""
    return np.median(samples, axis=0), samples.min(axis=0), samples.max(axis=0)


def compare_samples(names_a, samples_a, names_b, samples_b, *,
                    tolerance: float = DEFAULT_TOLERANCE,
                    epsilon: float = DEFAULT_EPSILON) -> dict:
    """Compare per-scalar medians, allowing each binary's own run-to-run range.

    ``samples_*`` are ``runs x scalars`` arrays in the same name order. A scalar is
    over when the two observed ranges do not overlap and the median delta beats the
    noise floor (``epsilon + tolerance * scale``). Requiring non-overlap keeps a
    descriptor that is stable within one invocation but noisy across invocations
    from being gated.
    """
    names_a = list(names_a)
    names_b = list(names_b)
    a = np.atleast_2d(np.asarray(samples_a, dtype=np.float64))
    b = np.atleast_2d(np.asarray(samples_b, dtype=np.float64))
    where_a = {name: i for i, name in enumerate(names_a)}
    where_b = {name: i for i, name in enumerate(names_b)}
    shared = sorted(set(where_a) & set(where_b))
    missing = sorted(set(where_a) ^ set(where_b))
    runs = int(max(a.shape[0], b.shape[0]))
    if not shared:
        return {"shared": 0, "missing": missing, "runs": runs,
                "max_relative": None, "max_absolute": None, "max_within": None,
                "over": [], "tolerance": tolerance, "epsilon": epsilon}

    index_a = [where_a[name] for name in shared]
    index_b = [where_b[name] for name in shared]
    median_a, low_a, high_a = _summary(a[:, index_a])
    median_b, low_b, high_b = _summary(b[:, index_b])
    delta = np.abs(median_a - median_b)
    scale = np.maximum(np.maximum(np.abs(median_a), np.abs(median_b)), epsilon)
    relative = delta / scale
    floor = epsilon + tolerance * scale
    overlap = np.maximum(low_a, low_b) <= np.minimum(high_a, high_b)
    over = [
        {"name": name, "a": float(median_a[i]), "b": float(median_b[i]),
         "relative": float(relative[i]), "delta": float(delta[i]),
         "range_a": [float(low_a[i]), float(high_a[i])],
         "range_b": [float(low_b[i]), float(high_b[i])],
         "floor": float(floor[i])}
        for i, name in enumerate(shared)
        if not overlap[i] and delta[i] > floor[i]
    ]
    worst = int(np.argmax(relative))
    return {
        "shared": len(shared),
        "missing": missing,
        "runs": runs,
        "max_relative": float(relative[worst]),
        "max_relative_at": shared[worst],
        "max_absolute": float(delta.max()),
        "max_within": float(np.maximum(high_a - low_a, high_b - low_b).max()),
        "over": over,
        "tolerance": tolerance,
        "epsilon": epsilon,
    }


def compare_scalars(names_a, values_a, names_b, values_b,
                    tolerance: float = DEFAULT_TOLERANCE,
                    epsilon: float = DEFAULT_EPSILON) -> dict:
    """One run per binary: a convenience wrapper over :func:`compare_samples`."""
    return compare_samples(names_a, [values_a], names_b, [values_b],
                           tolerance=tolerance, epsilon=epsilon)


def _run_samples(binary, audio, runs: int):
    """Run one binary ``runs`` times.

    Returns ``(names, scalars, vector_names, vectors)``, each sample array shaped
    ``runs x dims``. The vector block is the one the ranker reads, so a binary has
    to agree on it too.
    """
    names = vnames = None
    rows, vrows = [], []
    with tempfile.TemporaryDirectory() as tmp:
        for i in range(runs):
            output = Path(tmp) / f"{i}.json"
            doc = extractor.run(binary, audio, output)
            run_names, values = extractor.flatten(doc)
            run_vnames, vvalues = extractor.flatten_vectors(doc)
            if names is None:
                names, vnames = run_names, run_vnames
            elif run_names != names or run_vnames != vnames:
                raise extractor.ExtractorError(
                    "the extractor's descriptor names changed between runs")
            rows.append(values)
            vrows.append(vvalues)
    return names, np.vstack(rows), vnames, np.vstack(vrows)


def compare_binaries(binary_a, binary_b, audio, *, runs: int = DEFAULT_RUNS,
                     tolerance: float = DEFAULT_TOLERANCE,
                     epsilon: float = DEFAULT_EPSILON) -> dict:
    names_a, samples_a, vnames_a, vsamples_a = _run_samples(binary_a, audio, runs)
    names_b, samples_b, vnames_b, vsamples_b = _run_samples(binary_b, audio, runs)
    scalars = compare_samples(names_a, samples_a, names_b, samples_b,
                              tolerance=tolerance, epsilon=epsilon)
    vectors = compare_samples(vnames_a, vsamples_a, vnames_b, vsamples_b,
                              tolerance=tolerance, epsilon=epsilon)
    return {"scalars": scalars, "vectors": vectors}


def main() -> int:
    parser = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("a", help="first extractor binary")
    parser.add_argument("b", help="second extractor binary")
    parser.add_argument("audio", nargs="+", help="audio file(s) to compare")
    parser.add_argument("--runs", type=int, default=DEFAULT_RUNS,
                        help=f"runs per binary (default {DEFAULT_RUNS})")
    parser.add_argument("--tolerance", type=float, default=DEFAULT_TOLERANCE,
                        help=f"relative noise floor (default {DEFAULT_TOLERANCE:g})")
    parser.add_argument("--epsilon", type=float, default=DEFAULT_EPSILON,
                        help=f"absolute floor for near-zero scalars "
                             f"(default {DEFAULT_EPSILON:g})")
    parser.add_argument("--json", action="store_true", help="machine-readable output")
    args = parser.parse_args()

    failures = 0
    report = {}
    for audio in args.audio:
        result = compare_binaries(args.a, args.b, audio, runs=args.runs,
                                  tolerance=args.tolerance, epsilon=args.epsilon)
        report[audio] = result
        bad = any(part["missing"] or part["over"] for part in result.values())
        failures += 1 if bad else 0
        if not args.json:
            for kind in ("scalars", "vectors"):
                part = result[kind]
                if part["max_relative"] is None:
                    line = f"no shared {kind} ({len(part['missing'])} missing)"
                else:
                    line = (
                        f"{part['shared']} shared {kind}, "
                        f"max median relative {part['max_relative']:.2e} "
                        f"at {part['max_relative_at']}, "
                        f"largest observed range {part['max_within']:.2e}, "
                        f"{len(part['over'])} past the gate"
                    )
                print(("FAIL " if bad else "ok   ") + f"{audio}: " + line
                      + f" ({part['runs']} runs)")
    if args.json:
        print(json.dumps(report, indent=2))
    return 1 if failures else 0


if __name__ == "__main__":
    raise SystemExit(main())

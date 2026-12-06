"""Compare two extractor binaries on the same audio, scalar by scalar.

The worker image carries a locally built `streaming_extractor_music` with a
decode-once patch; the published AcousticBrainz binary is the fallback. This is
the check that they still agree on the 443 numeric leaves the model uses.

    uv run python -m tools.compare_extractor \
        /opt/spica-extractor/streaming_extractor_music \
        /tmp/published/streaming_extractor_music \
        tests/fixtures/*.flac

Exits non-zero when a shared scalar moves by more than ``--tolerance`` (relative,
0.1% by default) or a scalar exists in one output and not the other.
"""

from __future__ import annotations

import argparse
import json
import tempfile
from pathlib import Path

import numpy as np

from spica_analyzer import extractor


def compare_scalars(names_a, values_a, names_b, values_b,
                    tolerance: float = 1e-3) -> dict:
    """Max relative and absolute delta over the shared scalars, and what differs."""
    a = dict(zip(names_a, np.asarray(values_a, dtype=np.float64)))
    b = dict(zip(names_b, np.asarray(values_b, dtype=np.float64)))
    shared = sorted(set(a) & set(b))
    missing = sorted(set(a) ^ set(b))
    if not shared:
        return {"shared": 0, "missing": missing, "max_relative": None,
                "max_absolute": None, "over": []}
    av = np.array([a[name] for name in shared])
    bv = np.array([b[name] for name in shared])
    delta = np.abs(av - bv)
    scale = np.maximum(np.maximum(np.abs(av), np.abs(bv)), 1e-9)
    relative = delta / scale
    over = [
        {"name": name, "a": float(a[name]), "b": float(b[name]),
         "relative": float(rel)}
        for name, rel in zip(shared, relative) if rel > tolerance
    ]
    worst = int(np.argmax(relative))
    return {
        "shared": len(shared),
        "missing": missing,
        "max_relative": float(relative[worst]),
        "max_relative_at": shared[worst],
        "max_absolute": float(delta.max()),
        "over": over,
        "tolerance": tolerance,
    }


def compare_binaries(binary_a, binary_b, audio, tolerance: float = 1e-3) -> dict:
    with tempfile.TemporaryDirectory() as tmp:
        out_a = Path(tmp) / "a.json"
        out_b = Path(tmp) / "b.json"
        names_a, values_a = extractor.flatten(extractor.run(binary_a, audio, out_a))
        names_b, values_b = extractor.flatten(extractor.run(binary_b, audio, out_b))
    return compare_scalars(names_a, values_a, names_b, values_b, tolerance)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("a", help="first extractor binary")
    parser.add_argument("b", help="second extractor binary")
    parser.add_argument("audio", nargs="+", help="audio file(s) to compare")
    parser.add_argument("--tolerance", type=float, default=1e-3,
                        help="max relative delta (default 0.001)")
    parser.add_argument("--json", action="store_true", help="machine-readable output")
    args = parser.parse_args()

    failures = 0
    report = {}
    for audio in args.audio:
        result = compare_binaries(args.a, args.b, audio, args.tolerance)
        report[audio] = result
        bad = result["missing"] or result["over"]
        failures += 1 if bad else 0
        if not args.json:
            if result["max_relative"] is None:
                line = f"{audio}: no shared scalars ({len(result['missing'])} missing)"
            else:
                line = (
                    f"{audio}: {result['shared']} shared, "
                    f"max relative {result['max_relative']:.2e} "
                    f"at {result['max_relative_at']}, "
                    f"{len(result['over'])} over {args.tolerance:g}"
                )
            print(("FAIL " if bad else "ok   ") + line)
    if args.json:
        print(json.dumps(report, indent=2))
    return 1 if failures else 0


if __name__ == "__main__":
    raise SystemExit(main())

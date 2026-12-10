"""Rebuild the feature store from the raw extractor dumps.

Extraction is the expensive stage (~27 s a track); flattening is not. Every
analysis run keeps the extractor's own JSON under ``state/extract``, keyed by the
audio md5, so a changed feature contract (a new ``FEATURE_VERSION``, a field that
turned out to be useful) is rebuilt from those files instead of from audio.

    python -m tools.reflatten                 # rebuild every dumped track
    python -m tools.reflatten --limit 100     # try it on a slice first
    python -m tools.reflatten --reset-dims    # after changing the column set

``--reset-dims`` is the manual half of a feature-contract change: the dimension
registry is global, so a new column set needs the old names removed before they
can be recorded. It is an explicit operator action, never something the runtime
does on its own.
"""

from __future__ import annotations

import argparse
import gzip
import json
from pathlib import Path

from spica import config, features
from spica import ranker as ranker_module
from spica_analyzer import extractor
from spica_analyzer.pipeline import embed_pending


def _dumps(directory: Path) -> list[Path]:
    return sorted(directory.glob("*/*.json.gz"))


def _md5_of(path: Path) -> str:
    return path.name.split(".", 1)[0]


def run(limit: int | None = None, reset_dims: bool = False) -> dict:
    store = features.connect(create=True)
    if reset_dims:
        with store:
            store.execute("DELETE FROM feature_dims")
        store.close()
        store = features.connect(create=True)

    rows = store.execute(
        "SELECT track_id, audio_md5, year FROM track_features").fetchall()
    by_md5: dict[str, list[tuple[str, int]]] = {}
    for track_id, md5, year in rows:
        if md5:
            by_md5.setdefault(md5, []).append((track_id, int(year)))

    written = reused = missing = 0
    for path in _dumps(config.EXTRACT_DIR):
        md5 = _md5_of(path)
        targets = by_md5.get(md5)
        if not targets:
            missing += 1
            continue
        with gzip.open(path, "rt", encoding="utf-8") as fh:
            doc = json.load(fh)
        names, low = extractor.flatten(doc)
        vec_names, vec = extractor.flatten_vectors(doc)
        features.register_dimensions(store, names, vec_names)
        for track_id, year in targets:
            features.save(store, features.Feature(
                track_id=track_id, lowlevel=low, vectors=vec, year=year, md5=md5))
            written += 1
        reused += 1
        if limit is not None and reused >= limit:
            break

    ranker_module.fetch(config.RANKER_DIR)
    ranker = ranker_module.Ranker.load(config.RANKER_DIR)
    embedded = embed_pending(store, ranker, ranker_module.model_id(config.RANKER_DIR))
    store.close()
    return {"dumps": reused, "features": written, "unmatched_dumps": missing,
            "embedded": embedded}


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--limit", type=int, default=None,
                    help="stop after this many dumps")
    ap.add_argument("--reset-dims", action="store_true",
                    help="delete the dimension registry first (a new column set)")
    args = ap.parse_args()
    print(json.dumps(run(args.limit, args.reset_dims), indent=1))


if __name__ == "__main__":
    main()

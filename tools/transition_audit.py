"""Audit the transition penalty against recorded production picks.

For each logged pick, take the candidates the picker actually ranked, recompute
the old energy/valence penalty and the new station-scaled five-axis penalty, and
see whether the chosen track would still be in the top k. This is a re-rank of
the logged top list, not a full ranker replay: candidates outside the old top 64
are not visible here.
"""

from __future__ import annotations

import argparse
import json
import statistics
from pathlib import Path

from spica import config, store
from spica.picker import penalties
from spica.picker.library import Library

OLD_WEIGHT = 8.0
OLD_DEADBAND = 0.15


def _load(path: Path) -> list[dict]:
    if not path.is_file():
        return []
    return [json.loads(line) for line in path.read_text(encoding="utf-8").splitlines()
            if line.strip()]


def _on_air(plays: list[dict], stamp: str) -> dict:
    for entry in reversed(plays):
        if entry.get("t", "") <= stamp:
            return entry
    return {}


def _old_cost(track_id: str, tags: dict, on_air: dict) -> float:
    candidate = tags.get(track_id)
    last = tags.get(on_air.get("id", ""))
    if candidate is None or last is None:
        return 0.0
    energy = penalties.tag_store.TARGET["energy"]
    valence = penalties.tag_store.TARGET["valence"]
    jump = max(abs(float(candidate[energy]) - float(last[energy])),
               abs(float(candidate[valence]) - float(last[valence])))
    return OLD_WEIGHT * max(0.0, jump - OLD_DEADBAND)


def _new_cost(track_id: str, tags: dict, bpm: dict, scale, on_air: dict) -> float:
    return float(penalties.transition_penalty(
        [{"id": track_id}], tags, bpm, scale, [on_air.get("id", "")])[0])


def audit(station, picks: list[dict], plays: list[dict], lib: Library) -> dict:
    tags = lib.caches.tags()
    bpm = lib.caches.bpm()
    scale = lib.caches.transition_scale(station)
    old_costs: list[float] = []
    new_costs: list[float] = []
    top1_changes = 0
    lost_topk = 0
    gained_topk = 0
    audited = 0
    examples: list[tuple[float, str, str, float, float]] = []

    for pick in picks:
        top = pick.get("top") or []
        if not top:
            continue
        on_air = _on_air(plays, pick.get("t", ""))
        if not on_air:
            continue
        entries = []
        for entry in top:
            track_id = str(entry.get("id") or "")
            if not track_id:
                continue
            old = _old_cost(track_id, tags, on_air)
            new = _new_cost(track_id, tags, bpm, scale, on_air)
            score = float(entry.get("score") or 0.0)
            entries.append({
                "id": track_id,
                "artist": entry.get("artist", ""),
                "title": entry.get("title", ""),
                "old": old,
                "new": new,
                "score": score - old + new,
            })
        chosen = next((e for e in entries if e["id"] == pick.get("id")), None)
        if chosen is None:
            track_id = str(pick.get("id") or "")
            old = _old_cost(track_id, tags, on_air)
            new = _new_cost(track_id, tags, bpm, scale, on_air)
            post = pick.get("post")
            raw = pick.get("score")
            chosen = {
                "id": track_id,
                "artist": pick.get("artist", ""),
                "title": pick.get("title", ""),
                "old": old,
                "new": new,
                "score": (float(post) if post is not None else float(raw or 0))
                         - old + new,
            }
            entries.append(chosen)
        if not entries:
            continue
        entries.sort(key=lambda e: e["score"], reverse=True)
        k = min(max(1, station.pick_k), len(entries))
        old_top1 = max(entries, key=lambda e: e["score"] - e["new"] + e["old"])
        new_top1 = entries[0]
        if old_top1["id"] != new_top1["id"]:
            top1_changes += 1
        old_k = {e["id"] for e in sorted(
            entries, key=lambda e: e["score"] - e["new"] + e["old"],
            reverse=True)[:k]}
        new_k = {e["id"] for e in entries[:k]}
        if chosen["id"] in old_k and chosen["id"] not in new_k:
            lost_topk += 1
        if chosen["id"] not in old_k and chosen["id"] in new_k:
            gained_topk += 1
        old_costs.append(chosen["old"])
        new_costs.append(chosen["new"])
        audited += 1
        delta = chosen["new"] - chosen["old"]
        examples.append((delta, chosen["artist"], chosen["title"],
                         chosen["old"], chosen["new"]))

    examples.sort(reverse=True)
    return {
        "station": station.id,
        "audited": audited,
        "scale": scale,
        "old_mean": statistics.fmean(old_costs) if old_costs else 0.0,
        "new_mean": statistics.fmean(new_costs) if new_costs else 0.0,
        "old_median": statistics.median(old_costs) if old_costs else 0.0,
        "new_median": statistics.median(new_costs) if new_costs else 0.0,
        "increased": sum(1 for a, b in zip(old_costs, new_costs) if b > a + 1e-9),
        "top1_changes": top1_changes,
        "lost_topk": lost_topk,
        "gained_topk": gained_topk,
        "examples": examples[:8],
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--station", default="all")
    parser.add_argument("--limit", type=int, default=0,
                        help="only the newest N picks (0 = all)")
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args()

    stations = {station.id: station for station in config.load_stations()}
    if args.station not in stations:
        raise SystemExit(f"no station {args.station!r}; have {sorted(stations)}")
    station = stations[args.station]
    lib = Library(store.conn())
    picks = _load(station.history_file.with_suffix(".picks.jsonl"))
    plays = _load(station.history_file)
    if args.limit:
        picks = picks[-args.limit:]
    result = audit(station, picks, plays, lib)
    if args.json:
        print(json.dumps({
            **result,
            "scale": result["scale"].__dict__,
        }, indent=2))
        return 0
    print(f"station {result['station']}: {result['audited']} picks")
    print(f"  scale: {result['scale']}")
    print(f"  chosen cost old mean/median {result['old_mean']:.3f}/"
          f"{result['old_median']:.3f}; new {result['new_mean']:.3f}/"
          f"{result['new_median']:.3f}; increased {result['increased']}")
    print(f"  top-1 changed {result['top1_changes']}; chosen lost top-k "
          f"{result['lost_topk']}, gained {result['gained_topk']}")
    print("  largest increases:")
    for delta, artist, title, old, new in result["examples"]:
        print(f"    {delta:+.3f}  {artist} — {title}  ({old:.2f} → {new:.2f})")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

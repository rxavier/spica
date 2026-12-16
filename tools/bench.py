#!/usr/bin/env python3
"""Measure CPU time and RSS of a process tree over a fixed window.

Usage:
  python3 tools/bench.py --label picker-idle --duration 20 -- \
      ./spica serve

The command is started in its own session; after the duration (or when it exits)
the whole process group is sent SIGTERM. Output is one JSON object on stdout
(or appended to --out) with cpu seconds, CPU %, and RSS/peak RSS in KiB.
"""

from __future__ import annotations

import argparse
import json
import os
import signal
import statistics
import subprocess
import sys
import time
from pathlib import Path

TICK = os.sysconf("SC_CLK_TCK")
PAGE = os.sysconf("SC_PAGE_SIZE")


def children_of(pid: int) -> list[int]:
    out: list[int] = []
    task_dir = Path(f"/proc/{pid}/task")
    try:
        for task in task_dir.iterdir():
            try:
                text = (task / "children").read_text().strip()
            except OSError:
                continue
            if text:
                out.extend(int(x) for x in text.split())
    except OSError:
        pass
    return out


def tree(root: int) -> list[int]:
    seen: list[int] = []
    stack = [root]
    while stack:
        pid = stack.pop()
        if pid in seen:
            continue
        if not Path(f"/proc/{pid}").exists():
            continue
        seen.append(pid)
        stack.extend(children_of(pid))
    return seen


def proc_cpu(pid: int) -> float:
    try:
        data = Path(f"/proc/{pid}/stat").read_text()
    except OSError:
        return 0.0
    # comm may contain spaces/parens; split after the last ')'
    rest = data[data.rfind(")") + 2:].split()
    utime, stime = int(rest[11]), int(rest[12])
    return (utime + stime) / TICK


def proc_rss_kb(pid: int) -> int:
    try:
        data = Path(f"/proc/{pid}/statm").read_text().split()
        return int(data[1]) * PAGE // 1024
    except (OSError, ValueError, IndexError):
        return 0


def sample(root: int) -> tuple[float, int]:
    pids = tree(root)
    cpu = sum(proc_cpu(p) for p in pids)
    rss = sum(proc_rss_kb(p) for p in pids)
    return cpu, rss


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--label", required=True)
    ap.add_argument("--duration", type=float, default=20.0)
    ap.add_argument("--interval", type=float, default=0.1)
    ap.add_argument("--out", default="")
    ap.add_argument("--warmup", type=float, default=2.0)
    ap.add_argument("cmd", nargs=argparse.REMAINDER)
    args = ap.parse_args()
    cmd = args.cmd
    if cmd and cmd[0] == "--":
        cmd = cmd[1:]
    if not cmd:
        ap.error("command required after --")

    proc = subprocess.Popen(cmd, start_new_session=True)
    start_cpu, _ = sample(proc.pid)
    start_wall = time.monotonic()
    samples: list[tuple[float, float, int]] = []
    peak_rss = 0
    last_cpu = start_cpu
    try:
        while True:
            now = time.monotonic()
            if now - start_wall >= args.duration:
                break
            if proc.poll() is not None:
                break
            cpu, rss = sample(proc.pid)
            last_cpu = cpu
            samples.append((now - start_wall, cpu, rss))
            peak_rss = max(peak_rss, rss)
            time.sleep(args.interval)
        # Take one final reading before signalling, since /proc disappears after exit.
        cpu, rss = sample(proc.pid)
        if rss:
            last_cpu = cpu
            peak_rss = max(peak_rss, rss)
    finally:
        try:
            os.killpg(proc.pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            proc.wait()
        end_cpu = last_cpu

    wall = max(0.001, time.monotonic() - start_wall)
    cpu_delta = max(0.0, end_cpu - start_cpu)
    steady = [rss for (t, _, rss) in samples if t >= args.warmup]
    if not steady:
        steady = [rss for (_, _, rss) in samples] or [0]
    result = {
        "label": args.label,
        "cmd": cmd,
        "wall_s": round(wall, 3),
        "cpu_seconds": round(cpu_delta, 4),
        "cpu_percent": round(cpu_delta / wall * 100.0, 3),
        "peak_rss_kb": peak_rss,
        "steady_rss_kb": int(statistics.median(steady)),
        "samples": len(samples),
    }
    line = json.dumps(result)
    print(line)
    if args.out:
        with open(args.out, "a", encoding="utf-8") as fh:
            fh.write(line + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())

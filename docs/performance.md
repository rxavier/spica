# Performance gate results

The Go port must use **less CPU and less memory** than Python 0.27.1 on the same
host and state. This file records the methodology and the measured results.

## Harness

- Process CPU/RSS: `tools/bench.py` samples `/proc/<pid>/stat` and
  `/proc/<pid>/statm` across the process tree every 100 ms, reports total CPU
  seconds, CPU %, and steady/peak RSS.
- Model inference: Go benchmarks in `internal/models` (`BenchmarkRealRanker*`,
  `BenchmarkRealTagger*`) and an equivalent Python timing script over the same
  fixture. `GOMAXPROCS=1` and `OPENBLAS_NUM_THREADS=1` are set so the comparison
  is CPU-for-CPU against the single-threaded container configuration.
- Fixture: deterministic `lowlevel` (377 float32), `vector` (133 float32), year,
  context (3 x 256) and 100 / 8192 candidate embeddings. Published checkpoints:
  ranker `b31e0048`, tagger `df324b5f`.

## Results (AMD Ryzen 5 PRO 2400G, Linux amd64, Go 1.27 / Python 3.14)

| workload | Python 0.27.1 | Go port | gate |
|---|---|---|---|
| Picker idle, 2 stations, empty library (15 s) | 0.62 CPU-s, 4.08 %, 78.7 MB RSS | **0.02 CPU-s, 0.13 %, 18.6 MB RSS** | pass |
| Worker idle (12 s) | 0.19 CPU-s, 1.57 %, 43.9 MB RSS | **0.01 CPU-s, 0.08 %, 13.0 MB RSS** | pass |
| Ranker encode, 1 track | 0.650 ms | **0.065 ms** | pass |
| Tagger score, 1 row | 0.445 ms | **0.097 ms** | pass |
| Ranker score, 100 candidates | 5.63 ms | **4.90 ms** | pass |
| Ranker score, 8192 candidates | 296.97 ms | **259.43 ms** | pass |

### Live container measurements (Python baseline vs Go port, both MP3 192k)

Measured on two equivalent container stacks — the Python 0.27.1 baseline and the Go
port — against the same library and station configuration (MP3 192k), one listener
each, over 30-second windows, using cgroup `cpu.stat` and `memory.stat` (`anon`):

| container | Python baseline | Go port |
|---|---:|---:|
| picker | 1.87% avg CPU, 0.56 CPU-s, 103.0 MiB | 0.54%, 0.16 CPU-s, 106.1 MiB peak (75.9 MiB once idle) |
| worker | 0.16%, 0.05 CPU-s, 35.3 MiB | 0.02%, 0.01 CPU-s, 15.5 MiB |
| mixer (Liquidsoap, MP3) | 6.47%, 1.94 CPU-s, 106.3 MiB | 5.49%, 1.65 CPU-s, 88.0 MiB |
| icecast | 1.17%, 0.35 CPU-s, 0.6 MiB | 1.26%, 0.38 CPU-s, 1.4 MiB |
| **stack total** | **9.65%, 2.90 CPU-s, 245.2 MiB** | **7.31%, 2.19 CPU-s, 211.0 MiB** |

The Go picker's RSS briefly rose to ~106 MiB during the scored-pick window because GC
retained the temporary heap and returned to ~76 MiB; its steady CPU is still several
times lower than Python's.

Notes:

- The Python inference timings are process CPU time (`time.process_time`) with
  `OPENBLAS_NUM_THREADS=1`, matching the container environment. Unbounded
  OpenBLAS multithreading lowers Python wall time by spending more CPU; the Go
  inference path is deliberately single-threaded, so CPU-seconds are lower and
  the pick loop does not compete with the rest of the host.
- Go model inference uses a small AVX2/FMA dot product and a 1x4 weight-row
  kernel (`internal/models/*_amd64.s`) with a portable scalar fallback. The
  `head.0` linear folds the context-summary term once per context instead of
  once per candidate. Numeric parity on the published checkpoints is verified by
  `TestRealModelParity` (max abs diff: embedding ~8e-7, logits ~2e-6,
  tags ~3e-5).
- The ranker/tagger benchmarks and the full HTTP/worker/model workloads remain
  runnable through the checked-in commands; re-run them on the target host before
  a release and update the table above.

## Reproduce

```sh
go test ./...
# model parity + benchmarks (download the pinned checkpoints into a temp dir first)
SPICA_PARITY_FIXTURE=/tmp/parity.json \
SPICA_RANKER_DIR=/tmp/models/ranker \
SPICA_TAGGER_DIR=/tmp/models/tagger \
GOMAXPROCS=1 go test -run TestRealModelParity -v ./internal/models

python3 tools/bench.py --label go-picker-idle --duration 15 -- \
  env SPICA_CONFIG=... SPICA_STATE=... SPICA_ANALYSIS=0 ./spica serve
```

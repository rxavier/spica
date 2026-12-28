# The bundled Essentia extractor

The worker image builds `streaming_extractor_music` from the Essentia commit
AcousticBrainz used for its `2.1_beta2` release (`e3940c0`), with two patches:
`decode-once.patch` and the portable-compiler-flags `platform-flags.patch`. The
recipe, pinned source hashes, patches and licence notice live in
[`deploy/extractor/`](../deploy/extractor/); see
[`deploy/extractor/README.md`](../deploy/extractor/README.md) for the build and
update procedure.

## What the patch changes

The published AcousticBrainz binary decodes and downmixes the input four times:

1. metadata and md5 audio hash;
2. replay gain;
3. analysis network 1 (low-level, loudness, rhythm, tuning);
4. analysis network 2 (beats loudness and tonal descriptions).

`decode-once.patch` changes only that plumbing. It decodes the file once with
`AudioLoader -> MonoMixer -> Resample` into a mono analysis-rate buffer, derives
md5/codec from the same metadata pass, computes replay gain from the buffer, and
feeds both descriptor networks from chunked `VectorInput` sources. The descriptor
algorithms and their parameters are unchanged. The silent-file and
opposite-channel fallback paths are preserved.

The patch also removes the second pass's duplicate decode; it does **not** reuse
the tuning pass's spectral peaks. Reusing those peaks was prototyped and dropped:
the tuning pass costs only 0.07 s, so the code change was not worth while.

The worker build compiles the patched source with
`-O3 -msse4.2 -ffp-contract=off` on x86_64 (and `-O3 -ffp-contract=off` on
aarch64) and links the same libav 0.8.16, FFTW 3.3.2, TagLib 1.9.1,
libsamplerate 0.1.8 and libyaml 0.1.5 versions pinned by
`deploy/extractor/build.sh`, producing a static binary for x86_64 or
experimental aarch64.

## Measured speed

Same Linux x86_64 host, median of three runs per file. The source build is the
patched static build shipped in the worker image.

| track | published static | patched source build | faster by |
|---|---:|---:|---:|
| 103 s 44.1 kHz FLAC | 4.64 s | **3.16 s** | ~32% |
| 78 s 44.1 kHz FLAC | 3.54 s | **2.41 s** | ~32% |
| 66 s 48 kHz 24-bit FLAC | 5.49 s | **2.84 s** | ~48% |
| 367 s 48 kHz 24-bit FLAC | 29.2 s | **15.0 s** | ~49% |
| 639 s MP3 | 31.3 s | **19.3 s** | ~38% |

Across the set, the patched build is roughly 30% faster on 44.1 kHz files and
about 50% faster on the longer 48 kHz 24-bit and lossy files, where the repeated
decodes dominated more of the total.

The progression on the 103 s FLAC was:

| build | time |
|---|---:|
| published static binary | 4.61–5.06 s |
| plain source build, same pinned sources | 3.70–3.82 s |
| decode-once, `-O2` | 3.35–3.54 s |
| decode-once, `-O3 -march=native` | 3.16–3.29 s |
| final build, `-O3 -msse4.2 -ffp-contract=off` | **3.16 s** (median) |

Modern compiler toolchain and dynamic runtime accounted for the first ~23% over
the published binary; decode-once added the remaining ~10% on 44.1 kHz audio.
After the patch, the remaining cost of that 103 s track is:

| stage | time |
|---|---:|
| rhythm (beat tracker, onset, danceability) | 0.97 s |
| low-level raw chain | 0.68 s |
| low-level equal-loudness chain | 0.68 s |
| tonal (HPCP, key, chords) | 0.59 s |
| decode | 0.23 s |
| replay gain | 0.16 s |
| tuning pass | 0.07 s |

## Throughput and backfill

A four-minute track takes about five or six seconds of one core, extraction included.
100,000 tracks is roughly 160 core-hours, so run the worker with a few processes and
expect the first backfill to take days. Tracks that share audio are extracted once,
keyed by md5; a new embedding model re-embeds from stored features without decoding
anything.

## Platforms and fallback

The worker image bundles static builds for **x86_64 and aarch64**. x86_64 is the
primary platform. **aarch64 (arm64) support is experimental**: AcousticBrainz never
published an arm64 extractor, so the arm64 worker builds the pinned Essentia source
itself. FFTW 3.3.2 is built scalar (it has no usable aarch64 NEON path) and libav
0.8.16 uses its generic C decoder because it predates AArch64 assembly. An initial
`compare-extractor` check against the x86_64 build passed on sampled FLAC audio
(443 scalars and 133 vectors, zero past the gate), but arm64 should be checked with
that tool on representative tracks and benchmarked on real hardware before being
trusted as production-equivalent.

A source checkout without the worker image can still fetch the published
x86_64/i686 binary at runtime. That published archive does not exist for arm64;
arm64 source checkouts need the worker image or `SPICA_EXTRACTOR`. Other
architectures skip the extractor build and leave analysis off, so stations pick
randomly with the guards.

## Rebuilding from saved features

If a feature-contract change needs a rebuild from the saved raw extractor JSON, run:

```sh
spica-worker reflatten [--limit N] [--reset-dims]
```

## Output parity

The descriptor maths is unchanged, but the rebuild uses a different compiler and
runtime from the published binary, so outputs are compared rather than assumed
identical. The extractor is itself not bit-deterministic: the published binary
also shifts some spectral descriptors by 1–2% and the embedding by ~1e-4 cosine
between two runs on the same loud-starting track.

Source build versus published static binary:

- 71 high-level classifier probabilities: max absolute difference ~`2.6e-4`,
  mean ~`3e-5` on the comparison track; on a quiet-starting 48 kHz FLAC the
  difference is ~`6e-6`.
- Ranker embedding: cosine `0.999976` on the 103 s track; across five tracks
  `0.99987–1.00000`. Tracks starting with silence come out essentially exact
  (`1.000000` cosine).
- Low-level scalars: second-derivative spectral moments move slightly, within
  the published binary's own run-to-run spread; the largest differences occur on
  loud starts, not on the patched build alone.
- On the loud-start 103 s FLAC, high-level difference was ~`5e-4` and embedding
  cosine `0.999991` — inside the published binary's own noise.

The comparison tool in the worker image runs each binary repeatedly and compares
per-scalar medians, ignoring deltas inside the extractor's own run-to-run range
and a 5% relative / 0.001 absolute floor:

```sh
spica-worker compare-extractor \
    /opt/spica-extractor/streaming_extractor_music \
    /tmp/published/streaming_extractor_music \
    track.flac
```

Use `--runs` for more samples and `--json` for the full report.

## Relationship to the model contract

The shipped ranker and tagger were trained on AcousticBrainz descriptors, and
the worker produces features locally with this extractor. The parity above is
why the local features are compatible with that contract: high-level drift is
well inside AcousticBrainz's own multi-submission variance, and the ranker's
embedding is effectively unchanged. AcousticBrainz's stored descriptors remain
training data only; production features always come from one uniform local
analysis pass over the library's audio.

## Licensing

The Essentia extractor is AGPL-3.0-or-later. The worker image and the
`spica-worker` binary that runs it are AGPL; the picker binary is MIT and does
not import the analyzer. The complete corresponding source for the pinned
Essentia and third-party builds is identified in `deploy/extractor/build.sh`,
with the only Essentia modification in `deploy/extractor/decode-once.patch`.
Keep both available when running the worker as a network service; see
[`deploy/extractor/NOTICE`](../deploy/extractor/NOTICE) for the third-party
inventory.

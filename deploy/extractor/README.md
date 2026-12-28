# Bundled extractor

`Dockerfile`'s `extractor` stage builds `streaming_extractor_music` from the
Essentia commit AcousticBrainz used for its 2.1_beta2 release, with two local
patches: `decode-once.patch` and `platform-flags.patch`.

- `build.sh` pins every source by URL and SHA-256, builds the same
  libav/fftw/taglib/libsamplerate/libyaml versions, and produces a fully static
  binary for x86_64 or aarch64. The stage runs on the build platform: native
  x86_64/arm64 builds use the host compiler; an amd64 build host cross-compiles
  the aarch64 build with `gcc-aarch64-linux-gnu`.
- `decode-once.patch` is the functional deviation from upstream Essentia. The
  published extractor decodes the file four times (metadata/md5, replay gain,
  and each of the two analysis networks); the patch decodes once and feeds the
  chains from that buffer.
- `platform-flags.patch` keeps the x86 SSE compiler flags off non-x86 targets
  and preserves compiler flags supplied by the build environment.
- The stage is cached by Docker. It runs during `docker compose build`, never at
  container start, and its toolchain never reaches the worker image.

**arm64/aarch64 is experimental.** AcousticBrainz never published an arm64
extractor, so the arm64 worker builds the pinned Essentia source locally. FFTW
is built scalar (no aarch64 NEON in 3.3.2), and libav 0.8.16 uses its generic C
decoder because it predates AArch64 assembly support. Initial parity checks
pass `spica-worker compare-extractor` on sampled audio, but arm64 should be
validated with that tool on representative tracks and benchmarked on real
hardware before being treated as production-equivalent. Other architectures
still exit without a binary; there is no published arm64 archive to fall back
to, so source checkouts without the worker image need `SPICA_EXTRACTOR` or a
built worker image.

To update the extractor, change the Essentia commit/hash in `build.sh`, refresh
`decode-once.patch` against that commit, rebuild the worker image, and compare it
with the published binary before adopting it:

    spica-worker compare-extractor \
        /opt/spica-extractor/streaming_extractor_music \
        /tmp/published/streaming_extractor_music \
        track.flac

The extractor is not bit-deterministic: the same binary moves some descriptors by a
few percent between runs. The tool runs each binary five times, compares the 443
shared scalars by their per-run medians, and only flags a scalar whose two observed
ranges do not overlap and whose median delta exceeds a 5% relative / 0.001 absolute
noise floor. Use `--runs` for more samples and `--json` for the full report. Keep the
patch and `build.sh` available: they are the Corresponding Source for the AGPL
binary in the worker image.

# Bundled extractor

`Dockerfile`'s `extractor` stage builds `streaming_extractor_music` from the
Essentia commit AcousticBrainz used for its 2.1_beta2 release, with one local
change: `decode-once.patch`.

- `build.sh` pins every source by URL and SHA-256, builds the same
  libav/fftw/taglib/libsamplerate/libyaml versions, and produces a fully static
  x86_64 binary.
- `decode-once.patch` is the only deviation from upstream Essentia. The
  published extractor decodes the file four times (metadata/md5, replay gain,
  and each of the two analysis networks); the patch decodes once and feeds the
  chains from that buffer.
- The stage is cached by Docker. It runs during `docker compose build`, never at
  container start, and its toolchain never reaches the worker image.

x86_64 only: AcousticBrainz published no arm64 extractor, and this build is
pinned to the x86_64-era libav. On other architectures `build.sh` exits without a
binary; there is no published archive to fall back to, so the worker reports the
platform as unsupported and leaves analysis off.

To update the extractor, change the Essentia commit/hash in `build.sh`, refresh
`decode-once.patch` against that commit, rebuild the worker image, and compare it
with the published binary before adopting it:

    uv run python -m tools.compare_extractor \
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

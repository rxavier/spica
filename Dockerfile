# Two images from one build:
#
#   final   the picker: MIT, static Go binary (~15 MB).
#   worker  the picker's modules plus the AGPL analyzer/extractor.
#
# The analyzer's Essentia extractor is built here, once, from the pinned source
# commit and Spica's patches (deploy/extractor). The result is a static x86_64
# binary (plus experimental aarch64) copied into the worker image; the ranker
# weights are fetched at runtime.
ARG GO_VERSION=1.27
# Build the static Go binaries natively on the build host and cross-compile with
# GOOS/GOARCH; running the Go compiler inside QEMU for linux/arm64 is several
# times slower than native cross-compilation.
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal

ARG TARGETOS
ARG TARGETARCH
RUN TOS=${TARGETOS:-linux}; TARCH=${TARGETARCH:-$(go env GOARCH)}; \
    CGO_ENABLED=0 GOOS=$TOS GOARCH=$TARCH \
    go build -trimpath -ldflags="-s -w" -o /out/spica ./cmd/spica && \
    CGO_ENABLED=0 GOOS=$TOS GOARCH=$TARCH \
    go build -trimpath -ldflags="-s -w" -o /out/spica-worker ./cmd/spica-worker

FROM alpine:3.22 AS runtime

RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=builder /out/spica /usr/local/bin/spica
COPY deploy/extractor/NOTICE /usr/share/doc/spica/NOTICE
COPY deploy/extractor/build.sh deploy/extractor/decode-once.patch deploy/extractor/platform-flags.patch /usr/share/doc/spica/
COPY LICENSE LICENSE-AGPL-3.0 /usr/share/doc/spica/

EXPOSE 8030
CMD ["/usr/local/bin/spica"]

# The extractor is native code from the 2014 Essentia/waf generation, so the
# build stage needs Python 2 and the EOL buster toolchain. It is a build stage:
# none of this, and no Python 2, is in the worker image. The stage runs on the
# build platform and cross-compiles for TARGETARCH (x86_64 natively or aarch64
# via the cross toolchain); arm64 is experimental.
FROM --platform=$BUILDPLATFORM python:2.7-slim-buster@sha256:6c1ffdff499e29ea663e6e67c9b6b9a3b401d554d2c9f061f9a45344e3992363 AS extractor
ARG JOBS=
ARG TARGETARCH
ENV JOBS=${JOBS}
ENV SPICA_BUILD_TARGETARCH=${TARGETARCH}
COPY deploy/extractor /build
RUN bash /build/build.sh

# The worker runs the analyzer, so it gets the AGPL command. Nothing the picker
# binary imports contains analyzer code; the boundary is the image (and cmd).
FROM runtime AS worker
# ffmpeg's EBU R128 filter extracts the per-track loudness scan once during
# analysis; the picker turns scans into cue metadata with no audio decode.
RUN apk add --no-cache ffmpeg
COPY --from=builder /out/spica-worker /usr/local/bin/spica-worker
COPY --from=extractor /out /opt/spica-extractor
CMD ["/usr/local/bin/spica-worker"]

# The default target is the picker image. It comes last on purpose.
FROM runtime AS final

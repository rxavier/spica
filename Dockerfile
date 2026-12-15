# Two images from one build:
#
#   final   the picker: MIT, numpy and the web stack. ~200 MB on Alpine.
#   worker  the picker plus spica_analyzer (AGPL, see spica_analyzer/NOTICE).
#
# The analyzer's Essentia extractor is built here, once, from the pinned source
# commit and Spica's patch (deploy/extractor). The result is a static x86_64
# binary copied into the worker image; the ranker weights are fetched at runtime.
# Both images are Alpine; the static extractor needs no glibc at runtime.
ARG BASE=python:3.14-alpine
FROM ${BASE} AS builder

COPY --from=ghcr.io/astral-sh/uv:0.10.0 /uv /bin/uv

WORKDIR /app
ENV UV_COMPILE_BYTECODE=1 \
    UV_LINK_MODE=copy

COPY pyproject.toml uv.lock ./
RUN uv sync --frozen --no-dev --no-install-project --extra vectors

FROM ${BASE} AS runtime

WORKDIR /app
# The ranker/tagger work is small single-row batches. OpenBLAS worker threads cost
# 3-5x the CPU on the picker's candidate scoring for no wall-time gain, so keep
# BLAS single-threaded in both the picker and worker images.
ENV PYTHONUNBUFFERED=1 \
    PATH="/app/.venv/bin:$PATH" \
    OPENBLAS_NUM_THREADS=1 \
    OMP_NUM_THREADS=1

COPY --from=builder /app/.venv /app/.venv
COPY spica ./spica

EXPOSE 8030
CMD ["python", "-m", "spica.app"]

# The extractor is native code from the 2014 Essentia/waf generation, so the
# build stage needs Python 2 and the EOL buster toolchain. It is a build stage:
# none of this, and no Python 2, is in the worker image. On non-x86_64 hosts the
# script exits without a binary and the worker uses the runtime fetch fallback.
FROM python:2.7-slim-buster@sha256:6c1ffdff499e29ea663e6e67c9b6b9a3b401d554d2c9f061f9a45344e3992363 AS extractor
ARG JOBS=
ENV JOBS=${JOBS}
COPY deploy/extractor /build
RUN bash /build/build.sh

# The worker runs the analyzer, so it gets the AGPL package. Nothing in spica/
# imports it; the boundary is the image, not just the module.
FROM runtime AS worker
COPY spica_analyzer ./spica_analyzer
COPY --from=extractor /out /opt/spica-extractor
CMD ["python", "-m", "spica.worker"]

# The default target is the picker image. It comes last on purpose.
FROM runtime AS final

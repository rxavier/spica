# Two images from one build:
#
#   final   the picker: MIT, numpy and the web stack. ~200 MB on Alpine.
#   worker  the picker plus spica_analyzer (AGPL, see spica_analyzer/NOTICE).
#
# The analyzer's Essentia extractor is fetched at runtime, not built here: it is a
# static binary from the AcousticBrainz archive, and the beta1 models are fetched
# beside it. That keeps the non-commercial artefacts out of the image and out of
# this repository. Both images are Alpine; nothing needs glibc any more.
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
ENV PYTHONUNBUFFERED=1 \
    PATH="/app/.venv/bin:$PATH"

COPY --from=builder /app/.venv /app/.venv
COPY spica ./spica

EXPOSE 8030
CMD ["python", "-m", "spica.app"]

# The worker runs the analyzer, so it gets the AGPL package. Nothing in spica/
# imports it; the boundary is the image, not just the module.
FROM runtime AS worker
COPY spica_analyzer ./spica_analyzer
CMD ["python", "-m", "spica.worker"]

# The default target is the picker image. It comes last on purpose.
FROM runtime AS final

# syntax=docker/dockerfile:1.7
#
# Quran API v2 — fully self-contained image.
#
#   docker build -t quran-api .
#   docker run --rm -p 8080:8080 quran-api
#
# Three stages:
#   1. corpus   — Python turns data/*.json into SQLite under /dist
#   2. build    — Go compiles the static binary
#   3. runtime  — Alpine + binary + corpus, ~900 MB total
#
# Build args:
#   BUILD_TARGETS — comma list passed to scripts/build_db (default: all)
#   GO_VERSION    — pin Go toolchain
#   PY_VERSION    — pin Python toolchain
#
# To skip corpus baking (e.g. when mounting it at runtime), pass
#   --build-arg SKIP_CORPUS=1
# and bind-mount /data when running.

ARG GO_VERSION=1.24
ARG PY_VERSION=3.12
ARG SKIP_CORPUS=0

# ---------------------------------------------------------------------------
# 1. Corpus stage — Python builds the SQLite databases from the JSON tree.
# ---------------------------------------------------------------------------
FROM python:${PY_VERSION}-slim AS corpus
ARG BUILD_TARGETS=all
WORKDIR /src
# Wave 3.9: hash randomization off + UTC timezone for byte-reproducible
# sqlite output across machines. SOURCE_DATE_EPOCH is the canonical
# reproducible-builds env var; honoured by zstandard frame headers when set.
ENV PIP_DISABLE_PIP_VERSION_CHECK=1 \
    PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PYTHONHASHSEED=0 \
    TZ=UTC \
    LC_ALL=C.UTF-8 \
    SOURCE_DATE_EPOCH=1704067200
COPY requirements.txt ./
RUN --mount=type=cache,target=/root/.cache/pip \
    pip install -r requirements.txt
COPY scripts/ ./scripts/
COPY data/ ./data/
RUN python -m scripts.build_db --target ${BUILD_TARGETS} --out /dist \
 && ls -lh /dist

# ---------------------------------------------------------------------------
# 2. Build stage — compile the Go server.
# ---------------------------------------------------------------------------
FROM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
RUN apk add --no-cache build-base sqlite-dev
ENV CGO_ENABLED=1 GOFLAGS=-trimpath
# Cache module downloads independently of source changes.
COPY go-server/go.mod go-server/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go mod download
COPY go-server/ ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go test ./... \
 && go build -tags="sqlite_fts5" -ldflags="-s -w" -o /out/quran-api ./cmd/quran-api

# ---------------------------------------------------------------------------
# 3a. Runtime stage (bare) — binary only, corpus mounted at /data.
#     Build with:  docker build --target runtime-bare -t quran-api:bare .
#     Run with:    docker run -v $(pwd)/dist:/data:ro -p 8080:8080 quran-api:bare
# ---------------------------------------------------------------------------
FROM alpine:3.20 AS runtime-bare
RUN apk add --no-cache ca-certificates sqlite-libs tini wget \
 && addgroup -S quran && adduser -S -G quran -H -s /sbin/nologin quran
WORKDIR /app
COPY --from=build /out/quran-api /usr/local/bin/quran-api
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/v2/health | grep -q '"status":"ok"' || exit 1
ENV ADDR=:8080 \
    DIST_DIR=/data \
    GOMEMLIMIT=400MiB \
    CDN_OWNER="" \
    CDN_REPO="" \
    CDN_REF=main
EXPOSE 8080
USER quran
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/quran-api"]

# ---------------------------------------------------------------------------
# 3b. Runtime stage (default) — bare + corpus baked in.
#     This is the LAST stage so `docker build .` (no --target) yields a
#     fully-self-contained image. `--chown` keeps it to a single layer.
# ---------------------------------------------------------------------------
FROM runtime-bare AS runtime
USER root
COPY --from=corpus --chown=quran:quran /dist/ /data/
USER quran

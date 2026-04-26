# Quran API v2 — architecture

A high-throughput, read-only REST API over the Quran corpus. Single static Go
binary + a handful of mmap'd SQLite files. No /v1 surface — everything lives
under `/v2`.

| Layer       | Choice                                                  |
| ----------- | ------------------------------------------------------- |
| Runtime     | Single Go binary on Fly.io (or any container host)      |
| Storage     | ~857 MB SQLite (mmap, FTS5, zstd-compressed text)       |
| Search      | FTS5 + indexed root/lemma columns                       |
| Wire format | JSON, MessagePack (`?format=msgpack`)                   |
| Fonts       | Catalog only; binaries served via Statically.io CDN     |

Verses are addressed by canonical integer ids: `verse_id = surah * 1000 + ayah`.

## Sizes (per corpus DB)

| Domain        | Source size | DB size | Win |
| ------------- | ----------: | ------: | --: |
| core          |      325 MB |   38 MB |  9× |
| translations  |      395 MB |  152 MB |  3× |
| tafsirs       |      1.3 GB |  627 MB |  2× |
| audio         |      281 MB |   19 MB | 15× |
| resources     |       30 MB |   21 MB | 1.5×|
| **total**     |    **3.1 GB** | **857 MB** | **3.6×** |

Plus 876 MB of fonts handed off to a CDN entirely.

## Local dev

```bash
# 1. Build the corpus from data/*.json (Python)
python3 -m scripts.build_db --out dist

# 2. Build + run the Go server
cd go-server
go build -o quran-api ./cmd/quran-api
DIST_DIR=../dist ADDR=:8181 ./quran-api

# 3. Smoke test
curl localhost:8181/v2/verse/2:255
curl 'localhost:8181/v2/search?q=رحمن&limit=5'
```

## Smoke / regression testing

```bash
# Snapshot a known-good baseline against a running server
python3 tests/smoke/run_smoke.py capture \
    --base http://localhost:8181 --out tests/smoke/fixtures-baseline

# Verify a server still matches that baseline
python3 tests/smoke/run_smoke.py replay \
    --base http://localhost:8181 --against tests/smoke/fixtures-baseline
```

## Routes

| Method | Path                                                | Notes                                     |
| ------ | --------------------------------------------------- | ----------------------------------------- |
| GET    | `/v2/health`                                        |                                           |
| GET    | `/v2/verse/{key}`                                   | `{key}` = `2:255` or canonical id `2255`  |
| GET    | `/v2/verse/{key}?words=true&morphology=true`        | Inline embeds                             |
| GET    | `/v2/verse/{key}/words`                             |                                           |
| GET    | `/v2/verse/{key}/morphology`                        |                                           |
| GET    | `/v2/verse/{key}/translation/{tid}`                 | zstd-decoded text + footnotes             |
| GET    | `/v2/verse/{key}/tafsir/{tid}`                      | zstd-decoded HTML                         |
| GET    | `/v2/verse/{key}/audio/{rid}`                       | URL + packed segments                     |
| GET    | `/v2/verse/{key}/transliteration/{lang}`            |                                           |
| GET    | `/v2/verse/{key}/themes`                            |                                           |
| GET    | `/v2/verse/{key}/similar`                           |                                           |
| GET    | `/v2/verse/{key}/mutashabihat`                      |                                           |
| GET    | `/v2/range/{field}/{n}`                             | `field` = page,juz,hizb,ruku,manzil,surah |
| GET    | `/v2/search?q=...&type=fts\|root\|lemma\|exact`     | FTS5-backed                               |
| GET    | `/v2/word/{wid}`                                    |                                           |
| GET    | `/v2/surahs`, `/v2/surah/{id}`, `/v2/surah/{id}/...`|                                           |
| GET    | `/v2/catalogs/{translations,tafsirs,recitations,transliterations,surah-info-langs}` | |
| GET    | `/v2/fonts`, `/v2/fonts/{id}`                       | Catalog with CDN URLs                     |
| GET    | `/v2/fonts/{id}/{filename}`                         | 302 to Statically.io                      |

Add `?format=msgpack` to any v2 endpoint for binary output.

## Deployment

The root `Dockerfile` builds **corpus + Go binary in one image** — no host
toolchain required.

```bash
# Local: one command
docker build -t quran-api .
docker run --rm -p 8080:8080 quran-api

# Or via compose
docker compose up --build
```

Variants:

| Target            | When to use                                           |
| ----------------- | ----------------------------------------------------- |
| `runtime`         | Default: corpus baked into image (~1.5 GB total)      |
| `runtime-bare`    | Mount `./dist:/data:ro` instead — fast Go iteration   |

```bash
# Skip corpus stage (faster rebuilds while editing Go)
docker build --target runtime-bare -t quran-api:bare .
docker run --rm -p 8080:8080 -v $(pwd)/dist:/data:ro quran-api:bare
```

Fly.io:

```bash
fly deploy
```

The corpus is immutable per deploy. To refresh:

```bash
python3 scripts/scrape_qul.py
python3 scripts/sync_morphology.py
docker build -t quran-api .   # corpus rebuilt automatically inside the image
fly deploy
```

## Font CDN (Statically.io)

Font binaries (876 MB) are not shipped in the Docker image. The API returns
CDN URLs that Statically.io serves directly from this repo's `data/fonts/`
tree on GitHub:

```
GET /v2/fonts/238            → { files: { "p1.woff2": "https://cdn.statically.io/gh/<owner>/<repo>/<ref>/data/fonts/238/p1.woff2", ... } }
GET /v2/fonts/238/p1.woff2   → 302 redirect to the CDN URL
```

Configure via env vars (passed in `fly.toml`, `docker-compose.yml`, or `-e`):

| Var          | Required | Notes                                                  |
| ------------ | :------: | ------------------------------------------------------ |
| `CDN_OWNER`  | yes      | GitHub owner where `data/fonts/` lives                 |
| `CDN_REPO`   | yes      | Repo name                                              |
| `CDN_REF`    | no       | Branch / tag / **commit SHA** (default: `main`)        |

Pin `CDN_REF` to a commit SHA in production — Statically caches per-ref
forever and never re-fetches a pinned ref. Unset both `CDN_OWNER` and
`CDN_REPO` to disable CDN rewriting; `/v2/fonts/:id/:filename` then returns
`503 cdn_not_configured`.

## GitHub Container Registry image

Every push to `main` and every `v*.*.*` tag publishes a multi-arch image to
GHCR via `.github/workflows/docker-publish.yml`:

```bash
docker pull ghcr.io/<owner>/quran-api:edge        # latest main
docker pull ghcr.io/<owner>/quran-api:v1.0.0      # release
docker pull ghcr.io/<owner>/quran-api:latest      # latest release

docker run --rm -p 8080:8080 \
  -e CDN_OWNER=<owner> -e CDN_REPO=quran-api \
  ghcr.io/<owner>/quran-api:edge
```

Multi-arch (`linux/amd64`, `linux/arm64`), GHA cache, SBOM + provenance
attestations are all on.

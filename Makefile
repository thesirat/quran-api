.PHONY: corpus corpus-core corpus-translations corpus-tafsirs corpus-audio corpus-resources \
        consolidate build run test smoke smoke-capture clean docker docker-bare docker-run \
        bundles sdk-ts sdk-go openapi-fetch openapi-examples

PY ?= ./venv/bin/python
GO ?= /opt/homebrew/bin/go

corpus:
	$(PY) -m scripts.build_db --out dist

corpus-core:
	$(PY) -m scripts.build_db --target core --out dist

corpus-translations:
	$(PY) -m scripts.build_db --target translations --out dist

corpus-tafsirs:
	$(PY) -m scripts.build_db --target tafsirs --out dist

corpus-audio:
	$(PY) -m scripts.build_db --target audio --out dist

corpus-resources:
	$(PY) -m scripts.build_db --target resources --out dist

build:
	cd go-server && $(GO) build -trimpath -tags="sqlite_fts5" -ldflags="-s -w" -o quran-api ./cmd/quran-api

run: build
	DIST_DIR=./dist ADDR=:8181 ./go-server/quran-api

test:
	cd go-server && $(GO) test -race ./...

smoke-capture:
	$(PY) tests/smoke/run_smoke.py capture --base http://127.0.0.1:8181 --out tests/smoke/fixtures-baseline

smoke:
	$(PY) tests/smoke/run_smoke.py replay --base http://127.0.0.1:8181 --against tests/smoke/fixtures-baseline

docker:
	docker build -t quran-api:latest .

docker-bare:
	docker build --target runtime-bare -t quran-api:bare .

docker-run: docker
	docker run --rm -p 8080:8080 --name quran-api quran-api:latest

clean:
	rm -rf dist/ go-server/quran-api tests/smoke/fixtures-* dist/bundles

# ---------------------------------------------------------------------------
# Wave 3.1: merge core+audio+resources+translations into one quran.db.
# Tafsirs.db stays separate (cold giant).
# Run AFTER `make corpus`. The Go runtime auto-detects quran.db when present.
# ---------------------------------------------------------------------------
consolidate:
	$(PY) -m scripts.build_db.consolidate --in dist --out dist
	@echo "consolidated → dist/quran.db ($$(du -h dist/quran.db | cut -f1))"

# ---------------------------------------------------------------------------
# Wave 2.11: precompute bundles for top URLs
# ---------------------------------------------------------------------------
bundles:
	cd go-server && $(GO) build -trimpath -tags="sqlite_fts5" -o ../dist/build-bundles ./cmd/build-bundles
	DIST_DIR=./dist ./dist/build-bundles
	rm -f ./dist/build-bundles

# ---------------------------------------------------------------------------
# Wave 2.12: SDK generation from OpenAPI spec
#
# openapi-fetch  → fetches the live spec into sdk/openapi.json
# sdk-ts         → generates TS types via openapi-typescript (npx, no install)
# sdk-go         → generates a Go client via oapi-codegen
#
# These targets assume the server is running at http://127.0.0.1:8181 (run
# `make run` in another terminal first). For CI use openapi.json directly
# from internal/api/openapi.yaml (converted via the embedded handler).
# ---------------------------------------------------------------------------
openapi-fetch:
	mkdir -p sdk
	curl -sf http://127.0.0.1:8181/v2/openapi.json > sdk/openapi.json
	@echo "wrote sdk/openapi.json ($$(wc -c < sdk/openapi.json) bytes)"

sdk-ts: openapi-fetch
	mkdir -p sdk/ts
	npx --yes openapi-typescript sdk/openapi.json -o sdk/ts/api.d.ts
	@echo "wrote sdk/ts/api.d.ts"

# Bake real captured response examples into a sibling spec file.
# Output goes to dist/openapi.examples.yaml — copy over openapi.yaml
# when satisfied (or publish as a separate examples spec).
openapi-examples:
	mkdir -p dist
	cd go-server && $(GO) run -tags="sqlite_fts5" ./cmd/openapi-examples \
		-in internal/api/openapi.yaml \
		-dist ../dist \
		-out ../dist/openapi.examples.yaml
	@echo "wrote dist/openapi.examples.yaml ($$(wc -c < dist/openapi.examples.yaml) bytes)"

sdk-go: openapi-fetch
	mkdir -p sdk/go
	$(GO) run github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@latest \
		-package quranapi -generate types,client \
		-o sdk/go/quranapi.gen.go sdk/openapi.json
	@echo "wrote sdk/go/quranapi.gen.go"

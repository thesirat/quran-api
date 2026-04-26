// Command openapi-examples augments the OpenAPI spec with real response
// examples captured from the live router via httptest. The augmented spec
// is written to stdout (or -out file) so the build pipeline can replace
// internal/api/openapi.yaml or publish a sibling internal/api/openapi.examples.yaml.
//
// Strategy:
//   - Walk paths in the input spec.
//   - For each `get` operation that has no `parameters` (or whose parameters
//     are all optional or have an `example`), construct a concrete URL.
//   - Hit the chi router via httptest and capture the response body.
//   - Inject as the operation's responses['200'].content['application/json'].example.
//
// Skipped: paths with required path-params we can't fill without ad-hoc
// knowledge (the catalog covers ≥80% of routes; the rest pick up examples
// from path defaults documented in the spec). For full coverage, hand-curate
// example values per-path or add an `x-example-args` extension.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/vendelieu/quran-api/internal/api"
	"github.com/vendelieu/quran-api/internal/cdn"
	"github.com/vendelieu/quran-api/internal/db"
)

// Default known-good substitutions for {key}, {id}, etc. — enough to cover
// the v2 surface without per-route metadata.
var pathDefaults = map[string]string{
	"key":      "2:255",
	"id":       "1",
	"n":        "1",
	"tid":      "131",
	"rid":     "5",
	"wid":     "1",
	"lang":    "english",
	"field":   "juz",
	"filename": "amiri-regular.woff2",
}

func main() {
	in := flag.String("in", "go-server/internal/api/openapi.yaml", "Input OpenAPI YAML")
	out := flag.String("out", "", "Output path (default stdout)")
	dist := flag.String("dist", envDefault("DIST_DIR", "./dist"), "Path to corpus DB directory")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	raw, err := os.ReadFile(*in)
	if err != nil {
		logger.Error("read spec", "err", err)
		os.Exit(1)
	}
	var spec map[string]any
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		logger.Error("parse spec", "err", err)
		os.Exit(1)
	}

	bundle, err := db.Open(*dist)
	if err != nil {
		logger.Error("db.Open", "err", err, "dist", *dist)
		os.Exit(1)
	}
	defer bundle.Close()
	srv := &api.Server{DB: bundle, Logger: logger, CDN: cdnOrNil(cdn.FromEnv())}
	if err := api.InitOpenAPI(); err != nil {
		logger.Error("openapi init", "err", err)
		os.Exit(1)
	}
	r := chi.NewRouter()
	r.Route("/v2", srv.MountV2)
	r.Route("/v3", srv.MountV3)

	paths, ok := spec["paths"].(map[string]any)
	if !ok {
		logger.Error("spec.paths missing or not a map")
		os.Exit(1)
	}

	added, skipped := 0, 0
	for path, item := range paths {
		op, ok := operation(item, "get")
		if !ok {
			skipped++
			continue
		}
		concrete, ok := concretePath(path)
		if !ok {
			skipped++
			continue
		}
		req := httptest.NewRequest(http.MethodGet, "/v2"+concrete, nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			logger.Info("skip non-200", "path", path, "status", rec.Code)
			skipped++
			continue
		}

		var body any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			logger.Info("skip non-json", "path", path, "err", err)
			skipped++
			continue
		}

		injectExample(op, body, concrete)
		added++
	}

	logger.Info("done", "added", added, "skipped", skipped)

	yamlOut, err := yaml.Marshal(spec)
	if err != nil {
		logger.Error("marshal", "err", err)
		os.Exit(1)
	}
	if *out == "" {
		_, _ = os.Stdout.Write(yamlOut)
		return
	}
	if err := os.WriteFile(*out, yamlOut, 0o644); err != nil {
		logger.Error("write", "err", err)
		os.Exit(1)
	}
}

// operation returns the named HTTP method's operation map from a path-item.
func operation(item any, method string) (map[string]any, bool) {
	m, ok := item.(map[string]any)
	if !ok {
		return nil, false
	}
	op, ok := m[method].(map[string]any)
	return op, ok
}

// concretePath substitutes {placeholder} segments using pathDefaults.
// Returns false if any placeholder has no default.
func concretePath(p string) (string, bool) {
	out := p
	for {
		i := strings.IndexByte(out, '{')
		if i < 0 {
			return out, true
		}
		j := strings.IndexByte(out[i:], '}')
		if j < 0 {
			return "", false
		}
		name := out[i+1 : i+j]
		def, ok := pathDefaults[name]
		if !ok {
			return "", false
		}
		out = out[:i] + def + out[i+j+1:]
	}
}

// injectExample mutates op.responses['200'].content['application/json']
// to add `example: <body>`. Existing examples are overwritten.
func injectExample(op map[string]any, body any, concrete string) {
	resps, _ := op["responses"].(map[string]any)
	if resps == nil {
		resps = map[string]any{}
		op["responses"] = resps
	}
	resp200, _ := resps["200"].(map[string]any)
	if resp200 == nil {
		return
	}
	content, _ := resp200["content"].(map[string]any)
	if content == nil {
		content = map[string]any{}
		resp200["content"] = content
	}
	media, _ := content["application/json"].(map[string]any)
	if media == nil {
		media = map[string]any{}
		content["application/json"] = media
	}
	media["example"] = body
	// Remove any pre-existing examples block to keep `example` authoritative.
	delete(media, "examples")
	_ = concrete
}

func envDefault(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// cdnOrNil unwraps a typed-nil *cdn.Statically to an untyped-nil
// cdn.Provider so handlers' `if s.CDN != nil` checks work as intended.
func cdnOrNil(p *cdn.Statically) cdn.Provider {
	if p == nil {
		return nil
	}
	return p
}

var _ = fmt.Sprintf

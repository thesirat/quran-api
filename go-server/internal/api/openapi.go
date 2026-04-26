package api

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"
)

//go:embed openapi.yaml
var openapiYAML []byte

// openapiJSON is the YAML spec converted to JSON at startup. Computed once
// in initOpenAPI and served verbatim thereafter.
var openapiJSON []byte

// InitOpenAPI parses the embedded YAML once and caches the JSON form. Must be
// called before any /openapi.json request.
func InitOpenAPI() error {
	var doc any
	if err := yaml.Unmarshal(openapiYAML, &doc); err != nil {
		return fmt.Errorf("openapi yaml: %w", err)
	}
	doc = yamlToJSONCompat(doc)
	js, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("openapi json: %w", err)
	}
	openapiJSON = js
	return nil
}

// yamlToJSONCompat walks a yaml.v3-decoded value and converts
// `map[any]any` (which yaml.v3 emits) to `map[string]any` (which encoding/json
// requires for non-stringified keys).
func yamlToJSONCompat(v any) any {
	switch val := v.(type) {
	case map[any]any:
		out := make(map[string]any, len(val))
		for k, vv := range val {
			out[fmt.Sprint(k)] = yamlToJSONCompat(vv)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, vv := range val {
			out[k] = yamlToJSONCompat(vv)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, vv := range val {
			out[i] = yamlToJSONCompat(vv)
		}
		return out
	default:
		return val
	}
}

// MountSpec attaches /openapi.yaml, /openapi.json and /docs (Redoc) to the
// given router. Caller mounts this under /v2.
func (s *Server) MountSpec(r chi.Router) {
	r.Get("/openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
		_, _ = w.Write(openapiYAML)
	})
	r.Get("/openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(openapiJSON)
	})
}

// DocsHandler renders Redoc against /v2/openapi.json.
func DocsHandler() http.Handler {
	const html = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <title>Quran API — Reference</title>
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <link rel="icon" href="data:,">
  <style>body{margin:0;padding:0;}</style>
</head>
<body>
  <redoc spec-url="/v2/openapi.json"></redoc>
  <script src="https://cdn.redoc.ly/redoc/latest/bundles/redoc.standalone.js"></script>
</body>
</html>`
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(html))
	})
}

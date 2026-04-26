// Command build-bundles bakes precomputed responses for the top ~1% of
// URLs into dist/bundles/. The runtime middleware (internal/middleware/
// bundle.go) then serves them with zero DB calls and zero per-request
// compression.
//
// URLs enumerated:
//   - GET /v2/surahs                  (1 — small but hot)
//   - GET /v2/surah/{1..114}          (114)
//   - GET /v2/surah/{1..114}/info     (114, English only)
//   - GET /v2/surah/{1..114}/verses                          (114)
//   - GET /v2/surah/{1..114}/verses?include=translations:{tid} for top tids (114 × N)
//   - GET /v2/catalogs/translations   (1)
//   - GET /v2/catalogs/tafsirs        (1)
//   - GET /v2/catalogs/recitations    (1)
//   - GET /v2/catalogs/transliterations
//   - GET /v2/catalogs/surah-info-langs
//   - GET /v2/openapi.json
//   - GET /v3/<same surface as v2 above where the route exists>
//
// The full URL list is enumerated dynamically from the corpus catalogs
// (translation IDs are read from the live DB) so a corpus update reshapes
// the bundle set automatically.
//
// Each URL produces one or more files in dist/bundles/:
//   <sha1(canonical_url)>.json            (identity)
//   <sha1(canonical_url)>.json.gz         (gzip)
//   <sha1(canonical_url)>.json.br         (brotli, quality 11 — offline)
//
// Plus dist/bundles/index.json mapping (canonical_url) → entry. The total
// added image size is typically ~5–15 MB.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/go-chi/chi/v5"

	"github.com/vendelieu/quran-api/internal/api"
	"github.com/vendelieu/quran-api/internal/bundles"
	"github.com/vendelieu/quran-api/internal/cdn"
	"github.com/vendelieu/quran-api/internal/db"
)

func main() {
	dist := flag.String("dist", envDefault("DIST_DIR", "./dist"), "Path to corpus DB directory")
	out := flag.String("out", "", "Output directory (default: <dist>/bundles)")
	topTrans := flag.Int("top-translations", 8, "Top N most popular translations to bake per surah")
	popular := flag.String("popular-translations", "131,20,33,85,84,167,134,57",
		"Comma-separated translation_ids to bake per surah (overrides -top-translations when set)")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	bundle, err := db.Open(*dist)
	if err != nil {
		logger.Error("db.Open", "err", err, "dist", *dist)
		os.Exit(1)
	}
	defer bundle.Close()

	outDir := *out
	if outDir == "" {
		outDir = filepath.Join(*dist, "bundles")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		logger.Error("mkdir", "err", err)
		os.Exit(1)
	}
	logger.Info("baking bundles", "out", outDir, "corpus_version", bundle.CorpusVersion)

	// Construct a chi router that mirrors main.go's mounts. We do NOT mount
	// Compress here: the build tool emits its own br + gz copies offline.
	srv := &api.Server{DB: bundle, Logger: logger, CDN: cdnOrNil(cdn.FromEnv())}
	if err := api.InitOpenAPI(); err != nil {
		logger.Error("openapi init", "err", err)
		os.Exit(1)
	}
	r := chi.NewRouter()
	r.Route("/v2", srv.MountV2)
	r.Route("/v3", srv.MountV3)

	// Enumerate hot URLs.
	urls := enumerateURLs(bundle, *topTrans, *popular)
	logger.Info("enumerated urls", "count", len(urls))

	manifest := struct {
		CorpusVersion string                    `json:"corpus_version"`
		BuiltAt       string                    `json:"built_at"`
		Entries       map[string]bundles.Entry  `json:"entries"`
	}{
		CorpusVersion: bundle.CorpusVersion,
		BuiltAt:       time.Now().UTC().Format(time.RFC3339),
		Entries:       make(map[string]bundles.Entry, len(urls)),
	}

	var totalIn, totalGz, totalBr int64
	skipped := 0
	for _, u := range urls {
		key := bundles.CanonicalKey(u.path, u.query)
		body, ct, ok := fetch(r, u)
		if !ok {
			skipped++
			continue
		}
		stem := bundles.Hash(key)

		// identity
		idFile := stem + extOf(u.format)
		if err := os.WriteFile(filepath.Join(outDir, idFile), body, 0o644); err != nil {
			logger.Error("write identity", "url", u.path, "err", err)
			continue
		}
		totalIn += int64(len(body))

		// gzip (BestCompression — offline)
		gzFile := idFile + ".gz"
		gzBytes, err := gzipBytes(body)
		if err != nil {
			logger.Error("gzip", "url", u.path, "err", err)
			continue
		}
		if err := os.WriteFile(filepath.Join(outDir, gzFile), gzBytes, 0o644); err != nil {
			logger.Error("write gz", "url", u.path, "err", err)
			continue
		}
		totalGz += int64(len(gzBytes))

		// brotli (quality 11 — offline cost is irrelevant)
		brFile := idFile + ".br"
		brBytes, err := brotliBytes(body)
		if err != nil {
			logger.Error("brotli", "url", u.path, "err", err)
			continue
		}
		if err := os.WriteFile(filepath.Join(outDir, brFile), brBytes, 0o644); err != nil {
			logger.Error("write br", "url", u.path, "err", err)
			continue
		}
		totalBr += int64(len(brBytes))

		manifest.Entries[key] = bundles.Entry{
			ContentType: ct,
			Files: map[string]string{
				"identity": idFile,
				"gzip":     gzFile,
				"br":       brFile,
			},
			ETag: etagFor(bundle.CorpusVersion, key),
		}
	}

	// Write manifest.
	mf, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		logger.Error("marshal manifest", "err", err)
		os.Exit(1)
	}
	mf = append(mf, '\n')
	if err := os.WriteFile(filepath.Join(outDir, "index.json"), mf, 0o644); err != nil {
		logger.Error("write manifest", "err", err)
		os.Exit(1)
	}

	logger.Info("bake complete",
		"entries", len(manifest.Entries),
		"skipped", skipped,
		"identity_kb", totalIn/1024,
		"gzip_kb", totalGz/1024,
		"brotli_kb", totalBr/1024,
	)
}

type bakeURL struct {
	path   string
	query  string
	format string // "json" (only for now)
}

func enumerateURLs(b *db.Bundle, topN int, popular string) []bakeURL {
	var out []bakeURL

	// Static catalogs + spec.
	for _, p := range []string{
		"/v2/surahs", "/v2/openapi.json",
		"/v2/catalogs/translations", "/v2/catalogs/tafsirs",
		"/v2/catalogs/recitations", "/v2/catalogs/transliterations",
		"/v2/catalogs/surah-info-langs",
		"/v3/surahs", "/v3/openapi.json",
		"/v3/catalogs/translations", "/v3/catalogs/tafsirs",
		"/v3/catalogs/recitations", "/v3/catalogs/transliterations",
		"/v3/catalogs/surah-info-langs",
		"/v3/juz", "/v3/page", "/v3/hizb", "/v3/ruku", "/v3/manzil",
	} {
		out = append(out, bakeURL{path: p, format: "json"})
	}

	// Per-surah pages.
	for id := 1; id <= 114; id++ {
		idStr := strconv.Itoa(id)
		out = append(out,
			bakeURL{path: "/v2/surah/" + idStr, format: "json"},
			bakeURL{path: "/v3/surah/" + idStr, format: "json"},
			bakeURL{path: "/v2/surah/" + idStr + "/verses", format: "json"},
			bakeURL{path: "/v3/surah/" + idStr + "/verses", format: "json"},
			bakeURL{path: "/v2/surah/" + idStr + "/info", query: "lang=english", format: "json"},
			bakeURL{path: "/v3/surah/" + idStr + "/info", query: "lang=english", format: "json"},
		)
	}

	// Surah + popular translations.
	tids := parseInts(popular)
	if len(tids) == 0 {
		// Fallback: read first topN from catalog.
		if rows, err := b.ListTranslations(nil); err == nil {
			for i := 0; i < topN && i < len(rows); i++ {
				tids = append(tids, rows[i].ID)
			}
		}
	}
	for id := 1; id <= 114; id++ {
		idStr := strconv.Itoa(id)
		for _, tid := range tids {
			q := "include=translations:" + strconv.Itoa(tid)
			out = append(out,
				bakeURL{path: "/v2/surah/" + idStr + "/verses", query: q, format: "json"},
				bakeURL{path: "/v3/surah/" + idStr + "/verses", query: q, format: "json"},
			)
		}
	}

	// Seeded VOTD for the next 30 days (v3 only; the route doesn't exist on v2).
	today := time.Now().UTC()
	for i := 0; i < 30; i++ {
		d := today.AddDate(0, 0, i).Format("2006-01-02")
		out = append(out, bakeURL{path: "/v3/verses/random", query: "seed=" + d, format: "json"})
	}

	return out
}

func parseInts(s string) []int {
	if s == "" {
		return nil
	}
	var out []int
	cur := 0
	have := false
	for i := 0; i <= len(s); i++ {
		var c byte
		if i < len(s) {
			c = s[i]
		}
		if c >= '0' && c <= '9' {
			cur = cur*10 + int(c-'0')
			have = true
			continue
		}
		if have {
			out = append(out, cur)
			cur = 0
			have = false
		}
	}
	return out
}

func fetch(r http.Handler, u bakeURL) ([]byte, string, bool) {
	url := u.path
	if u.query != "" {
		url += "?" + u.query
	}
	req := httptest.NewRequest(http.MethodGet, url, nil)
	// We bake identity bodies and re-compress offline.
	req.Header.Del("Accept-Encoding")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return nil, "", false
	}
	ct := rec.Header().Get("Content-Type")
	return rec.Body.Bytes(), ct, true
}

func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := gz.Write(b); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func brotliBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := brotli.NewWriterLevel(&buf, brotli.BestCompression) // 11
	if _, err := w.Write(b); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func etagFor(corpusVersion, key string) string {
	h := sha1.New()
	_, _ = h.Write([]byte(corpusVersion))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(key))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte("json"))
	return `"` + hex.EncodeToString(h.Sum(nil)) + `"`
}

func extOf(format string) string {
	switch format {
	case "msgpack":
		return ".msgpack"
	default:
		return ".json"
	}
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

// Sort to keep manifest output deterministic.
var _ = sort.Strings
var _ = fmt.Sprintf

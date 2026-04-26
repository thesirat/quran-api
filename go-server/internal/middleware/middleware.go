// Package middleware provides cross-cutting HTTP behaviors: structured
// access logging, CORS, response compression, request id, panic recovery.
package middleware

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	kgzip "github.com/klauspost/compress/gzip"

	"github.com/vendelieu/quran-api/internal/encode"
)

type ctxKey int

const reqIDKey ctxKey = iota

// CORS adds permissive CORS headers (the API is read-only public data).
func CORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Accept, Content-Type")
		h.Set("Access-Control-Max-Age", "86400")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequestID stamps each request with a short hex id (used in logs).
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf [8]byte
		_, _ = rand.Read(buf[:])
		id := hex.EncodeToString(buf[:])
		w.Header().Set("X-Request-Id", id)
		ctx := context.WithValue(r.Context(), reqIDKey, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// AccessLog logs one structured line per request.
func AccessLog(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: 200}
			next.ServeHTTP(rec, r)
			id, _ := r.Context().Value(reqIDKey).(string)
			logger.Info("http",
				slog.String("id", id),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.String("query", r.URL.RawQuery),
				slog.Int("status", rec.status),
				slog.Int("bytes", rec.bytes),
				slog.Duration("dur", time.Since(start)),
				slog.String("ua", r.UserAgent()),
			)
		})
	}
}

// Recover swallows panics, logs them, returns 500.
func Recover(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					logger.Error("panic", "err", rec, "path", r.URL.Path)
					http.Error(w, `{"error":{"type":"internal_error","title":"Internal server error"}}`, http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// Compress negotiates response compression. It picks the strongest encoding
// the client lists in Accept-Encoding: brotli (preferred) > gzip > identity.
// Brotli at level 4 lands at gzip-BestSpeed-comparable CPU but ~25% smaller
// for the repetitive JSON+Arabic payloads this API serves. Skips entirely
// when the client lists no supported encoding (or lists each with q=0).
func Compress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc := negotiateEncoding(r.Header.Get("Accept-Encoding"))
		if enc == "" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Encoding", enc)
		w.Header().Add("Vary", "Accept-Encoding")

		var c compressor
		switch enc {
		case "br":
			c = brotli.NewWriterLevel(w, 4)
		case "gzip":
			gz, _ := kgzip.NewWriterLevel(w, kgzip.BestSpeed)
			c = gz
		default:
			next.ServeHTTP(w, r)
			return
		}
		defer c.Close()
		next.ServeHTTP(&compressWriter{ResponseWriter: w, comp: c}, r)
	})
}

// Gzip is a backwards-compatible alias for Compress.
//
// Deprecated: use Compress, which negotiates brotli + gzip.
func Gzip(next http.Handler) http.Handler { return Compress(next) }

// negotiateEncoding picks the best encoding the client will accept from
// br > gzip > "" (identity / no compression). Honors q-values: any encoding
// listed with q=0 is excluded. The wildcard "*" enables all known encodings.
func negotiateEncoding(header string) string {
	if header == "" {
		return ""
	}
	var brOK, gzOK bool
	for _, part := range strings.Split(header, ",") {
		token, q := parseEncodingPart(part)
		if q <= 0 {
			continue
		}
		switch token {
		case "br":
			brOK = true
		case "gzip":
			gzOK = true
		case "*":
			brOK = true
			gzOK = true
		}
	}
	switch {
	case brOK:
		return "br"
	case gzOK:
		return "gzip"
	}
	return ""
}

// parseEncodingPart parses one Accept-Encoding segment ("br;q=0.5") into
// (token, q). Default q is 1.0. Token is lowercased; whitespace is trimmed.
func parseEncodingPart(part string) (string, float64) {
	part = strings.TrimSpace(part)
	if part == "" {
		return "", 0
	}
	var token string
	q := 1.0
	for i, seg := range strings.Split(part, ";") {
		seg = strings.TrimSpace(seg)
		if i == 0 {
			token = strings.ToLower(seg)
			continue
		}
		eq := strings.IndexByte(seg, '=')
		if eq < 0 {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(seg[:eq]), "q") {
			continue
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(seg[eq+1:]), 64); err == nil {
			q = f
		}
	}
	return token, q
}

// ETag returns a middleware that emits a strong ETag on every GET response
// and short-circuits to 304 when the client's If-None-Match matches.
//
// The ETag is derived purely from (corpus_version, request path, canonical
// query string, negotiated format). The corpus is immutable per deploy, so
// the URL alone determines the body — we never buffer or hash it. This
// keeps the middleware effectively free, and pairs naturally with the
// 30-day s-maxage Cache-Control already in place: a CDN can revalidate a
// stale entry with one tiny round-trip.
func ETag(corpusVersion string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				next.ServeHTTP(w, r)
				return
			}
			tag := computeETag(corpusVersion, r)
			w.Header().Set("ETag", tag)
			if match := r.Header.Get("If-None-Match"); match != "" {
				for _, m := range splitIfNoneMatch(match) {
					if m == tag || m == "*" {
						w.WriteHeader(http.StatusNotModified)
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func computeETag(corpusVersion string, r *http.Request) string {
	h := sha1.New()
	h.Write([]byte(corpusVersion))
	h.Write([]byte{0})
	h.Write([]byte(r.URL.Path))
	h.Write([]byte{0})

	// Canonicalise query: sort keys, preserve all values per key in order.
	q := r.URL.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range q[k] {
			h.Write([]byte(k))
			h.Write([]byte{'='})
			h.Write([]byte(v))
			h.Write([]byte{'&'})
		}
	}
	h.Write([]byte{0})

	// Format negotiation affects body bytes.
	if encode.Negotiate(r) == encode.FormatMsgpack {
		h.Write([]byte("msgpack"))
	} else {
		h.Write([]byte("json"))
	}

	return `"` + hex.EncodeToString(h.Sum(nil)) + `"`
}

func splitIfNoneMatch(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		// Strip optional W/ weak prefix — corpus is immutable so weak/strong
		// equivalence is acceptable here.
		if strings.HasPrefix(p, "W/") {
			p = p[2:]
		}
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// CacheControl sets long TTLs on /v1 + /v2 responses (override per-route if
// needed). Static URL → static response (the corpus only changes via deploy).
func CacheControl(maxAge int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.Header().Set("Cache-Control",
					"public, max-age=86400, s-maxage=2592000, stale-while-revalidate=86400")
			}
			next.ServeHTTP(w, r)
		})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(s int) {
	r.status = s
	r.ResponseWriter.WriteHeader(s)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	n, err := r.ResponseWriter.Write(p)
	r.bytes += n
	return n, err
}

// compressor is the minimal surface a Compress middleware needs from the
// underlying encoder (gzip or brotli). Both klauspost/compress writers
// satisfy this; Flush is optional and detected via type assertion.
type compressor interface {
	io.Writer
	Close() error
}

// compressWriter wraps an http.ResponseWriter so that body bytes flow
// through the chosen compressor while header writes pass through unchanged.
// Content-Length, if any handler set one, is dropped because the original
// length no longer matches the compressed bytes on the wire.
type compressWriter struct {
	http.ResponseWriter
	comp compressor
}

func (c *compressWriter) WriteHeader(s int) {
	h := c.ResponseWriter.Header()
	h.Del("Content-Length")
	// Re-assert Vary: Accept-Encoding in case a downstream handler
	// Header().Set("Vary", ...) clobbered our earlier Add.
	addVaryUnique(h, "Accept-Encoding")
	c.ResponseWriter.WriteHeader(s)
}

// addVaryUnique appends value to the Vary header iff it isn't already
// listed (case-insensitive, comma-aware).
func addVaryUnique(h http.Header, value string) {
	for _, v := range h.Values("Vary") {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), value) {
				return
			}
		}
	}
	h.Add("Vary", value)
}

func (c *compressWriter) Write(p []byte) (int, error) { return c.comp.Write(p) }

func (c *compressWriter) Flush() {
	if f, ok := c.comp.(interface{ Flush() error }); ok {
		_ = f.Flush()
	}
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

var _ io.Writer = (*compressWriter)(nil)

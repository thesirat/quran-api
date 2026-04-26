package middleware

import (
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/vendelieu/quran-api/internal/bundles"
)

// BundleServe returns a middleware that consults the precomputed-bundles
// manifest before passing to the next handler. On a hit, the handler chain
// is bypassed entirely: the bundle file is streamed to the client with the
// pre-baked Content-Encoding (br > gzip > identity, matching the client's
// Accept-Encoding).
//
// X-Bundle-Hit: 1 is set on hits — useful for ops dashboards and load tests.
//
// Place this middleware AFTER RequestID/Recover/CORS but BEFORE Compress
// (we serve pre-compressed bytes; running Compress on top would re-encode).
//
// A nil or empty manifest makes this middleware a no-op (zero overhead
// beyond a map lookup that misses).
func BundleServe(m *bundles.Manifest) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if m == nil || len(m.Entries) == 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				next.ServeHTTP(w, r)
				return
			}
			key := bundles.CanonicalKey(r.URL.Path, r.URL.RawQuery)
			entry, ok := m.Lookup(key)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}

			enc, file := pickEncoding(entry, r.Header.Get("Accept-Encoding"))
			if file == "" {
				next.ServeHTTP(w, r)
				return
			}
			path := m.Path(file)
			if path == "" {
				next.ServeHTTP(w, r)
				return
			}
			f, err := os.Open(path)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			defer f.Close()
			stat, err := f.Stat()
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}

			h := w.Header()
			if entry.ContentType != "" {
				h.Set("Content-Type", entry.ContentType)
			}
			if enc != "identity" {
				h.Set("Content-Encoding", enc)
				addVaryUnique(h, "Accept-Encoding")
			}
			if entry.ETag != "" {
				h.Set("ETag", entry.ETag)
				if im := r.Header.Get("If-None-Match"); im != "" {
					for _, m := range splitIfNoneMatch(im) {
						if m == entry.ETag || m == "*" {
							w.WriteHeader(http.StatusNotModified)
							return
						}
					}
				}
			}
			h.Set("Content-Length", strconv.FormatInt(stat.Size(), 10))
			h.Set("X-Bundle-Hit", "1")
			w.WriteHeader(http.StatusOK)
			_, _ = io.Copy(w, f)
		})
	}
}

// pickEncoding chooses the strongest pre-baked encoding the client accepts,
// preferring br > gzip > identity. Returns ("", "") if the client supports
// no encoding for which we have a bundle.
func pickEncoding(e bundles.Entry, accept string) (string, string) {
	brOK, gzOK := false, false
	if accept != "" {
		for _, part := range strings.Split(accept, ",") {
			tok, q := parseEncodingPart(part)
			if q <= 0 {
				continue
			}
			switch tok {
			case "br":
				brOK = true
			case "gzip":
				gzOK = true
			case "*":
				brOK, gzOK = true, true
			}
		}
	}
	if brOK {
		if f, ok := e.Files["br"]; ok {
			return "br", f
		}
	}
	if gzOK {
		if f, ok := e.Files["gzip"]; ok {
			return "gzip", f
		}
	}
	if f, ok := e.Files["identity"]; ok {
		return "identity", f
	}
	return "", ""
}

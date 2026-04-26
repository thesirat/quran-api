// Package bundles loads + serves precomputed responses for the top ~1% of
// URLs (surahs, popular surah+translation views, surah-info, seeded
// verse-of-the-day for the next 30 days).
//
// Bundles are baked at corpus build time by cmd/build-bundles. Files live
// in dist/bundles/ as <sha1(url)>.<format>.<encoding> alongside an
// index.json manifest. The runtime middleware in internal/middleware/bundle.go
// looks up the manifest on every GET and, on a hit, serves the file
// directly — zero DB calls, zero per-request compression.
package bundles

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Entry is one precomputed bundle for a canonical URL: the available
// encodings and content type. The map key is the encoding ("identity",
// "gzip", "br"); the value is the on-disk filename relative to BaseDir.
type Entry struct {
	ContentType string            `json:"content_type"`
	Files       map[string]string `json:"files"` // encoding → filename
	ETag        string            `json:"etag,omitempty"`
}

// Manifest maps a canonical URL key (CanonicalKey output) to an Entry.
// Loaded once at startup; immutable thereafter.
type Manifest struct {
	BaseDir string
	Entries map[string]Entry
}

// Empty returns a no-op manifest. Use when the bundles directory is absent
// — the BundleServe middleware then becomes a pass-through.
func Empty() *Manifest { return &Manifest{Entries: map[string]Entry{}} }

// Load reads dist/bundles/index.json. Missing file returns Empty(), nil so
// callers can treat "no bundles baked" as a soft-disabled feature.
func Load(distDir string) (*Manifest, error) {
	base := filepath.Join(distDir, "bundles")
	idx := filepath.Join(base, "index.json")
	raw, err := os.ReadFile(idx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Empty(), nil
		}
		return nil, err
	}
	var m struct {
		Entries map[string]Entry `json:"entries"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &Manifest{BaseDir: base, Entries: m.Entries}, nil
}

// Lookup returns the Entry for a canonical URL or false.
func (m *Manifest) Lookup(canonicalURL string) (Entry, bool) {
	if m == nil {
		return Entry{}, false
	}
	e, ok := m.Entries[canonicalURL]
	return e, ok
}

// Path resolves a relative file from the manifest into an absolute path
// rooted at BaseDir. Defends against directory traversal in malformed
// manifests; returns "" if the resolved path escapes BaseDir.
func (m *Manifest) Path(file string) string {
	if file == "" || strings.Contains(file, "..") {
		return ""
	}
	p := filepath.Join(m.BaseDir, file)
	rel, err := filepath.Rel(m.BaseDir, p)
	if err != nil || strings.HasPrefix(rel, "..") {
		return ""
	}
	return p
}

// CanonicalKey produces the manifest key from a request path + raw query.
// Same canonicalisation as the ETag middleware: path + sorted&joined query.
func CanonicalKey(path, rawQuery string) string {
	if rawQuery == "" {
		return path
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return path + "?" + rawQuery
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.Grow(len(path) + len(rawQuery) + 8)
	b.WriteString(path)
	b.WriteByte('?')
	for i, k := range keys {
		for j, v := range q[k] {
			if i+j > 0 {
				b.WriteByte('&')
			}
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(v)
		}
	}
	return b.String()
}

// Hash returns the SHA-1 hex of the canonical URL key. Used as the file
// stem at build time; useful for callers that want stable filenames.
func Hash(canonicalURL string) string {
	h := sha1.Sum([]byte(canonicalURL))
	return hex.EncodeToString(h[:])
}

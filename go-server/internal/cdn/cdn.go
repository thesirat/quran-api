// Package cdn builds public URLs for assets that we no longer serve from
// the API itself (fonts, etc.). Today we point at https://statically.io,
// which is a free, CDN-fronted GitHub raw mirror — no signup, no per-request
// limits, automatic compression, ~50 ms p50 globally.
//
// URL shape:
//   https://cdn.statically.io/gh/<owner>/<repo>/<ref>/<path>
//
// `<ref>` is anything git resolves: a branch, tag, or full commit SHA.
// Pinning to a commit SHA makes responses immutable + forever-cacheable.
package cdn

import (
	"net/url"
	"os"
	"strings"
)

// Provider is a thin abstraction so we can swap to R2/Cloudflare later
// without touching call sites.
type Provider interface {
	FontURL(fontID, filename string) string
}

// StaticallyConfig is the runtime configuration. Read from env at boot.
type StaticallyConfig struct {
	// Owner/Repo of the GitHub repo where the data/fonts/ tree lives.
	// e.g. Owner="vendelieu", Repo="quran-api".
	Owner string
	Repo  string
	// Ref is a branch, tag, or full commit SHA. Defaults to "main".
	// Set to a commit SHA in production for immutability.
	Ref string
}

// Statically builds statically.io URLs.
type Statically struct{ cfg StaticallyConfig }

// NewStatically returns a provider, or nil if env vars are missing — call
// sites should fall back to API-served binaries in that case.
func NewStatically(cfg StaticallyConfig) *Statically {
	if cfg.Owner == "" || cfg.Repo == "" {
		return nil
	}
	if cfg.Ref == "" {
		cfg.Ref = "main"
	}
	return &Statically{cfg: cfg}
}

// FromEnv reads CDN_OWNER / CDN_REPO / CDN_REF; nil if owner+repo missing.
func FromEnv() *Statically {
	return NewStatically(StaticallyConfig{
		Owner: os.Getenv("CDN_OWNER"),
		Repo:  os.Getenv("CDN_REPO"),
		Ref:   os.Getenv("CDN_REF"),
	})
}

// FontURL returns the public URL for one font asset (or its variant). If
// `filename` contains nested path segments (e.g. "regular/p1.woff2"), each
// segment is escaped individually so slashes are preserved.
func (s *Statically) FontURL(fontID, filename string) string {
	parts := append([]string{"data", "fonts", fontID}, strings.Split(filename, "/")...)
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "https://cdn.statically.io/gh/" +
		url.PathEscape(s.cfg.Owner) + "/" +
		url.PathEscape(s.cfg.Repo) + "/" +
		url.PathEscape(s.cfg.Ref) + "/" +
		strings.Join(parts, "/")
}

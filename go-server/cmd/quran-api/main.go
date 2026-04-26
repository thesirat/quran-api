// Quran API v2 — Go + SQLite, single static binary.
//
// Reads dist/{core,translations,tafsirs,audio,resources}.db (built by
// scripts/build_db) and serves /v2 routes.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	"github.com/vendelieu/quran-api/internal/api"
	"github.com/vendelieu/quran-api/internal/bundles"
	"github.com/vendelieu/quran-api/internal/cache"
	"github.com/vendelieu/quran-api/internal/cdn"
	"github.com/vendelieu/quran-api/internal/codes"
	"github.com/vendelieu/quran-api/internal/db"
	"github.com/vendelieu/quran-api/internal/manifestsig"
	"github.com/vendelieu/quran-api/internal/metrics"
	"github.com/vendelieu/quran-api/internal/middleware"
)

func main() {
	addr := flag.String("addr", envDefault("ADDR", ":8080"), "HTTP listen address")
	dist := flag.String("dist", envDefault("DIST_DIR", "./dist"), "Path to corpus DB directory")
	metricsAddr := flag.String("metrics-addr", envDefault("METRICS_ADDR", ""),
		"Private metrics + pprof listen address (e.g. :9090). Empty disables.")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	// Wave 3.8: opt-in manifest signature verification. Set
	// MANIFEST_PUBKEY_FILE to a PEM ed25519 public key path; we'll refuse to
	// start if dist/manifest.json.sig is missing or doesn't match. Empty/unset
	// disables (backward compatible).
	if pubKeyPath := os.Getenv("MANIFEST_PUBKEY_FILE"); pubKeyPath != "" {
		pem, err := os.ReadFile(pubKeyPath)
		if err != nil {
			logger.Error("manifestsig pubkey", "err", err, "path", pubKeyPath)
			os.Exit(1)
		}
		pub, err := manifestsig.LoadPublicKey(pem)
		if err != nil {
			logger.Error("manifestsig parse", "err", err)
			os.Exit(1)
		}
		db.VerifyManifestSignature = manifestsig.Verifier(pub)
		logger.Info("manifest signature verification enabled", "pubkey", pubKeyPath)
	}

	bundle, err := db.Open(*dist)
	if err != nil {
		logger.Error("db.Open", "err", err, "dist", *dist)
		os.Exit(1)
	}
	defer bundle.Close()
	logger.Info("opened corpus", "dist", *dist)

	bundle.AttachCaches(buildCaches())
	logger.Info("attached caches",
		"verse_meta", "memo (lazy, ≤6236)",
		"verse_texts", "memo (lazy, ≤6236)",
		"trans_entries_lru", 400_000,
		"tafsir_entries_lru", 20_000)

	cdnProvider := cdn.FromEnv()
	if cdnProvider != nil {
		logger.Info("font CDN enabled", "provider", "statically.io")
	} else {
		logger.Info("font CDN disabled — set CDN_OWNER + CDN_REPO to enable")
	}

	bundleManifest, err := bundles.Load(*dist)
	if err != nil {
		logger.Warn("bundles.Load failed; serving without precomputed bundles", "err", err)
		bundleManifest = bundles.Empty()
	}
	if len(bundleManifest.Entries) > 0 {
		logger.Info("loaded precomputed bundles", "count", len(bundleManifest.Entries), "dir", *dist+"/bundles")
	}

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.AccessLog(logger))
	r.Use(metrics.Middleware)
	r.Use(middleware.Recover(logger))
	r.Use(middleware.CORS)
	// BundleServe runs BEFORE ETag/Compress: bundle hits carry their own
	// pre-baked ETag and Content-Encoding, so re-running those middlewares
	// would either no-op or mangle the body.
	r.Use(middleware.BundleServe(bundleManifest))
	r.Use(middleware.ETag(bundle.CorpusVersion))
	r.Use(middleware.Compress)
	r.Use(middleware.CacheControl(86400))

	metrics.BuildInfo.WithLabelValues(bundle.CorpusVersion, bundle.BuiltAt).Set(1)
	metrics.Registry.MustRegister(metrics.NewDBStatsCollector(map[string]*sql.DB{
		"core":         bundle.Core,
		"translations": bundle.Translations,
		"tafsirs":      bundle.Tafsirs,
		"audio":        bundle.Audio,
		"resources":    bundle.Resources,
	}))

	v2 := &api.Server{DB: bundle, Logger: logger, CDN: cdnOrNil(cdnProvider)}
	if err := api.InitOpenAPI(); err != nil {
		logger.Error("openapi init", "err", err)
		os.Exit(1)
	}

	r.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"name":"quran-api","versions":["v2","v3"],"docs":"/docs","openapi":"/v3/openapi.json"}`))
	})
	r.Mount("/docs", api.DocsHandler())
	r.Route("/v2", v2.MountV2)
	r.Route("/v3", v2.MountV3)

	// h2c (HTTP/2 cleartext) lets the Fly proxy speak HTTP/2 to the origin
	// without a TLS handshake. Browsers always go via Fly's TLS termination
	// so they're unaffected; SDKs that respect upstream h2 multiplex multiple
	// in-flight requests over one connection (helpful for surah-with-includes
	// where clients fan out N translation queries).
	h2s := &http2.Server{}
	srv := &http.Server{
		Addr:              *addr,
		Handler:           h2c.NewHandler(r, h2s),
		ReadTimeout:       10 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Wave 3.5: SIGHUP validates a new corpus on the mounted volume without
	// disturbing the running process. The deployment pattern is:
	//
	//   1. sidecar pulls a new corpus snapshot into DIST_DIR atomically.
	//   2. sidecar sends SIGHUP. We open the new corpus, log success or
	//      failure, and immediately close the validation handle. The
	//      currently-serving Bundle is unchanged.
	//   3. on success, the sidecar issues `fly machine restart`, which
	//      brings the new corpus live with zero in-flight request loss
	//      because Fly drains TCP gracefully.
	//
	// Hot in-process pointer swap is intentionally NOT done here: it
	// requires every db.Bundle reader to go through an atomic.Pointer,
	// which is a separate refactor. The 1-2 second restart window is fine
	// for an immutable read-only API behind a CDN.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hup:
				logger.Info("SIGHUP received; validating new corpus", "dist", *dist)
				probe, err := db.Open(*dist)
				if err != nil {
					logger.Error("new corpus FAILED validation; keeping current", "err", err)
					continue
				}
				logger.Info("new corpus validated successfully — issue `fly machine restart` to activate",
					"current_version", bundle.CorpusVersion,
					"new_version", probe.CorpusVersion)
				_ = probe.Close()
			}
		}
	}()

	if *metricsAddr != "" {
		go func() {
			if err := metrics.Serve(ctx, *metricsAddr, logger); err != nil {
				stop()
			}
		}()
	}

	go func() {
		logger.Info("listening", "addr", *addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("listen", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown", "err", err)
	}
}

func envDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// cdnOrNil returns p as a cdn.Provider, or an untyped nil if p is nil.
// Without this, a nil *cdn.Statically wrapped in cdn.Provider is non-nil.
func cdnOrNil(p *cdn.Statically) cdn.Provider {
	if p == nil {
		return nil
	}
	return p
}

// buildCaches constructs the in-process caches with Prometheus instrumentation.
//
// Capacities chosen for the 1 GB Fly tier (Wave 1.4 plan), with byte budgets
// derived from typical entry sizes:
//   - VerseMeta:  ≤ 6,236 entries × ~300 B  ≈ 2 MB
//   - VerseTexts: ≤ 6,236 entries × ~1 KB   ≈ 6 MB
//   - Range:      ≤ 758 entries (sum of page+juz+hizb+ruku+manzil+surah ranges)
//   - TransEntry: 400,000 × ~200 B          ≈ 80 MB
//   - TafsirEntry: 20,000 × ~5 KB           ≈ 100 MB
//
// All Memo caches are unbounded (corpus-bounded). Adjust LRU sizes if metrics
// show low hit-ratio + memory headroom.
func buildCaches() *db.Caches {
	c := func(name string) (hits, misses cache.Counter, entries cache.Gauge) {
		return metrics.CacheHits.WithLabelValues(name),
			metrics.CacheMisses.WithLabelValues(name),
			metrics.CacheEntries.WithLabelValues(name)
	}

	transHits, transMisses, transEntries := c("trans_entries")
	transLRU, err := cache.NewLRU[db.TransKey, db.TranslationEntry](400_000, transHits, transMisses, transEntries)
	if err != nil {
		// LRU.New only fails on capacity ≤ 0; constants above are safe.
		panic(err)
	}
	tafsirHits, tafsirMisses, tafsirEntries := c("tafsir_entries")
	tafsirLRU, err := cache.NewLRU[db.TransKey, db.TafsirEntry](20_000, tafsirHits, tafsirMisses, tafsirEntries)
	if err != nil {
		panic(err)
	}

	memo := func(name string, cap int) (h, m cache.Counter, e cache.Gauge) {
		return c(name)
	}

	hits, misses, entries := memo("verse_meta", 6300)
	verseMeta := cache.NewMemo[codes.VerseID, db.VerseMeta](6300, hits, misses, entries)
	hits, misses, entries = memo("verse_texts", 6300)
	verseTexts := cache.NewMemo[codes.VerseID, db.VerseTexts](6300, hits, misses, entries)
	hits, misses, entries = memo("range", 800)
	rangeMemo := cache.NewMemo[string, []db.VerseMeta](800, hits, misses, entries)
	hits, misses, entries = memo("surah", 114)
	surahMemo := cache.NewMemo[int, db.Surah](114, hits, misses, entries)
	hits, misses, entries = memo("surahs", 1)
	surahsMemo := cache.NewMemo[struct{}, []db.Surah](1, hits, misses, entries)
	hits, misses, entries = memo("translations_catalog", 1)
	translationsMemo := cache.NewMemo[struct{}, []db.Translation](1, hits, misses, entries)
	hits, misses, entries = memo("tafsirs_catalog", 1)
	tafsirsMemo := cache.NewMemo[struct{}, []db.Tafsir](1, hits, misses, entries)
	hits, misses, entries = memo("recitations_catalog", 1)
	recitationsMemo := cache.NewMemo[struct{}, []db.Recitation](1, hits, misses, entries)
	hits, misses, entries = memo("surah_info_langs", 1)
	silMemo := cache.NewMemo[struct{}, []map[string]any](1, hits, misses, entries)

	return &db.Caches{
		VerseMeta:      verseMeta,
		VerseTexts:     verseTexts,
		Range:          rangeMemo,
		Surah:          surahMemo,
		Surahs:         surahsMemo,
		Translations:   translationsMemo,
		Tafsirs:        tafsirsMemo,
		Recitations:    recitationsMemo,
		SurahInfoLangs: silMemo,
		TransEntry:     transLRU,
		TafsirEntry:    tafsirLRU,
	}
}

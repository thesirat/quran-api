// Package metrics exposes Prometheus instrumentation and pprof on a private
// listener (separate from /v2 traffic). Designed for in-cluster scraping;
// no auth, do not expose to the public internet.
//
// Counters and gauges declared here are intentionally process-global: the
// metrics endpoint is the single source of truth and there's no need for
// per-Bundle scoping.
package metrics

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Registry is the process-wide registry. We register a fresh one (instead of
// reusing prometheus.DefaultRegisterer) so the metrics endpoint reports only
// what this package owns.
var Registry = prometheus.NewRegistry()

var (
	HTTPRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "quran_api_http_requests_total",
		Help: "HTTP requests served, labeled by route pattern, method, and status class.",
	}, []string{"route", "method", "status"})

	HTTPDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "quran_api_http_request_duration_seconds",
		Help:    "End-to-end HTTP request duration.",
		Buckets: prometheus.ExponentialBucketsRange(0.0005, 5, 12), // 0.5ms..5s
	}, []string{"route", "method"})

	HTTPResponseBytes = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "quran_api_http_response_bytes",
		Help:    "Response body size in bytes (post-compression as written).",
		Buckets: prometheus.ExponentialBucketsRange(64, 1<<22, 12), // 64B..4MB
	}, []string{"route"})

	CacheHits = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "quran_api_cache_hits_total",
		Help: "In-process cache hits, labeled by cache name.",
	}, []string{"cache"})

	CacheMisses = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "quran_api_cache_misses_total",
		Help: "In-process cache misses, labeled by cache name.",
	}, []string{"cache"})

	CacheBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "quran_api_cache_size_bytes",
		Help: "Approximate in-memory size of each cache.",
	}, []string{"cache"})

	CacheEntries = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "quran_api_cache_entries",
		Help: "Number of entries currently held in each cache.",
	}, []string{"cache"})

	DBQueryDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "quran_api_db_query_duration_seconds",
		Help:    "SQLite query duration.",
		Buckets: prometheus.ExponentialBucketsRange(0.0001, 1, 12), // 100us..1s
	}, []string{"db", "op"})

	DBSlowQueries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "quran_api_db_slow_queries_total",
		Help: "Queries exceeding the slow-query threshold (default 5ms).",
	}, []string{"db", "op"})

	ZstdDecodeBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "quran_api_zstd_decode_bytes_total",
		Help: "Bytes decoded from zstd, labeled by domain (translations, tafsirs).",
	}, []string{"domain"})

	BuildInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "quran_api_build_info",
		Help: "Static build/runtime info as labels; value is always 1.",
	}, []string{"corpus_version", "built_at"})
)

func init() {
	Registry.MustRegister(
		HTTPRequests, HTTPDuration, HTTPResponseBytes,
		CacheHits, CacheMisses, CacheBytes, CacheEntries,
		DBQueryDuration, DBSlowQueries,
		ZstdDecodeBytes, BuildInfo,
	)
	// Standard process + Go runtime metrics — cheap and always useful.
	Registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
}

// Serve starts the private metrics + pprof listener. It returns once the
// listener has started; on ctx cancellation it shuts down gracefully.
// Returns an error from ListenAndServe on bind failure (logged here too).
func Serve(ctx context.Context, addr string, logger *slog.Logger) error {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(Registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	logger.Info("metrics listening", "addr", addr, "endpoints", []string{"/metrics", "/debug/pprof/"})
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("metrics listen", "err", err)
		return err
	}
	return nil
}

// StatusClass collapses an HTTP status code into "1xx".."5xx" for low-cardinality
// counter labels (avoids exploding the Prometheus series count per status).
func StatusClass(status int) string {
	if status < 100 || status > 599 {
		return "0xx"
	}
	return strconv.Itoa(status/100) + "xx"
}

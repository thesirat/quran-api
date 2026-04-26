package metrics

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
)

// Middleware records HTTP request count, duration, and response size,
// labeled by chi route pattern (low cardinality — bounded by the route table).
//
// Place AFTER chi's router has resolved the route — i.e. as a middleware
// inside a r.Use(...) chain on the same router that defines the routes.
// Outside chi (e.g. on a parent mux), RoutePattern() returns empty and we
// fall back to the raw URL path with cardinality clamped.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)

		route := routePattern(r)
		method := r.Method
		HTTPRequests.WithLabelValues(route, method, StatusClass(rec.status)).Inc()
		HTTPDuration.WithLabelValues(route, method).Observe(time.Since(start).Seconds())
		HTTPResponseBytes.WithLabelValues(route).Observe(float64(rec.bytes))
	})
}

func routePattern(r *http.Request) string {
	if rc := chi.RouteContext(r.Context()); rc != nil {
		if p := rc.RoutePattern(); p != "" {
			return p
		}
	}
	// Unmatched paths (404) — collapse into a single bucket so a hostile
	// client can't blow up our cardinality with random URLs.
	return "unmatched"
}

type recorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *recorder) WriteHeader(s int) {
	r.status = s
	r.ResponseWriter.WriteHeader(s)
}

func (r *recorder) Write(p []byte) (int, error) {
	n, err := r.ResponseWriter.Write(p)
	r.bytes += n
	return n, err
}

// Flush + Hijack pass-throughs so middleware.Compress and any future
// streaming handler keep working when stacked above this middleware.
func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Package api — response envelope helpers.
//
// Every handler routes through respond() / respondError() so the wire
// shape is uniform:
//
//	success → {"data": <T>, "meta"?: {...}}
//	error   → {"error": {"status", "code", "type", "title", "detail"?,
//	                     "errors"?: [...], "doc_url"?, "request_id"?}}
//
// `code` and `type` carry the same value for backwards compatibility — v2
// clients that read `type` keep working; v3 clients should prefer `code`
// (which is the JSON-API and Stripe-style convention).
package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/vendelieu/quran-api/internal/db"
	"github.com/vendelieu/quran-api/internal/encode"
)

// envelope is the success-side wire shape. We use a struct (not a map) so that
// `meta` is omitted when nil and field order is deterministic.
type envelope struct {
	Data any `json:"data"`
	Meta any `json:"meta,omitempty"`
}

// respond writes a 2xx response with the standard envelope.
//
// `meta` may be nil (it will be omitted from the JSON).
func respond(w http.ResponseWriter, r *http.Request, status int, data, meta any) {
	encode.Write(w, r, status, envelope{Data: data, Meta: meta})
}

// PageMeta describes a paginated slice. Use respondList to emit it together
// with RFC 8288 Link headers.
type PageMeta struct {
	Total  int `json:"total"`
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

// VerseStreamFn fetches one chunk of [VerseFull] given a slice of source
// VerseMeta rows. Used by streamVerses to fan out the include resolution
// chunk-by-chunk instead of materialising the whole list in memory.
type VerseStreamFn func(chunk []db.VerseMeta) ([]db.VerseFull, error)

// streamVerses writes a paginated JSON array of VerseFull progressively:
//
//	{"data":[ <chunk1...>, <chunk2...> ], "meta":{...}}
//
// Each chunk is resolved on-demand by fetch(). With Compress middleware
// upstream + h2c/HTTP-1.1 chunked transfer-encoding, the client sees the
// first verse arrive ~10–15 ms in (DB seek + first include resolve) instead
// of waiting for the full surah's tafsirs to decompress. Peak server-side
// memory drops from ~O(verses × tafsir-size) to ~O(chunkSize × tafsir-size).
//
// Constraints honoured:
//   - URL → response is still 1:1: chunk boundaries don't change body bytes
//     because we always emit the same JSON shape regardless of chunkSize.
//     Just keep chunkSize stable across deploys.
//   - msgpack negotiation falls back to non-streaming respondList: msgpack
//     arrays carry a length prefix, which we'd have to know up front.
//
// Fields projection (?fields=) is applied per-chunk via the fetch() callback,
// so callers don't need to thread fieldsSpec through.
func streamVerses(w http.ResponseWriter, r *http.Request,
	source []db.VerseMeta, page PageMeta, extra map[string]any,
	chunkSize int, fetch VerseStreamFn) {

	// Bail to non-streaming for msgpack — its arrays are length-prefixed.
	if encode.Negotiate(r) != encode.FormatJSON {
		full, err := fetch(source)
		if err != nil {
			respondError(w, r, http.StatusInternalServerError, "internal_error", "Internal server error", err.Error())
			return
		}
		respondList(w, r, full, page, extra)
		return
	}

	links := buildLinks(r, page)
	if h := encodeLinkHeader(links); h != "" {
		w.Header().Set("Link", h)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Vary", "Accept")
	// Compress middleware (gzip/brotli) and chunked transfer-encoding kick
	// in on the first Write. We never set Content-Length — would block
	// streaming and is wrong post-compression anyway.
	w.WriteHeader(http.StatusOK)

	bw := bufWriter{w: w}
	bw.WriteString(`{"data":[`)
	first := true
	if chunkSize <= 0 {
		chunkSize = 32
	}
	for i := 0; i < len(source); i += chunkSize {
		end := i + chunkSize
		if end > len(source) {
			end = len(source)
		}
		full, err := fetch(source[i:end])
		if err != nil {
			// Mid-stream — close the array, attach a trailing meta.error
			// node so non-streaming clients (json.Decode the whole body)
			// can still detect it. Then return.
			bw.WriteString(`],"meta":{"error":`)
			_ = json.NewEncoder(&bw).Encode(map[string]string{"detail": err.Error()})
			bw.WriteString("}}\n")
			bw.flush()
			return
		}
		for j := range full {
			if !first {
				bw.WriteByte(',')
			}
			first = false
			b, mErr := json.Marshal(full[j])
			if mErr != nil {
				continue
			}
			bw.Write(b)
		}
		bw.flush() // Push to client (CDN, browser) at the chunk boundary.
	}
	bw.WriteString(`],"meta":`)
	meta := mergePagedMeta(page, links, extra)
	mb, _ := json.Marshal(meta)
	bw.Write(mb)
	bw.WriteString("}\n")
	bw.flush()
}

// mergePagedMeta merges the standard pagination + links + caller extras into
// a single map. Mirrors the logic in respondList for consistency.
func mergePagedMeta(p PageMeta, links []linkRel, extra map[string]any) map[string]any {
	meta := map[string]any{
		"total":  p.Total,
		"limit":  p.Limit,
		"offset": p.Offset,
	}
	if len(links) > 0 {
		linkMap := make(map[string]string, len(links))
		for _, l := range links {
			linkMap[l.Rel] = l.URL
		}
		meta["links"] = linkMap
	}
	for k, v := range extra {
		meta[k] = v
	}
	return meta
}

// bufWriter is a thin wrapper that lets streamVerses both Write and Flush
// in one type. http.ResponseWriter satisfies io.Writer; not all of them
// satisfy http.Flusher (notably httptest.ResponseRecorder doesn't actually
// stream — flush() is a best-effort hint).
type bufWriter struct {
	w   http.ResponseWriter
	err error
}

func (b *bufWriter) Write(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	n, err := b.w.Write(p)
	if err != nil {
		b.err = err
	}
	return n, err
}

func (b *bufWriter) WriteByte(c byte) error {
	_, err := b.Write([]byte{c})
	return err
}

func (b *bufWriter) WriteString(s string) (int, error) { return b.Write([]byte(s)) }

func (b *bufWriter) flush() {
	if f, ok := b.w.(http.Flusher); ok {
		f.Flush()
	}
}

// respondList writes a 2xx response and emits Link: rel=self,next,prev,last
// (RFC 8288) when the slice is paginated. The links are also mirrored in
// `meta.links` for clients that prefer body-based navigation.
//
// `extra` is merged into the meta map alongside the standard pagination
// fields. Pass nil if the endpoint has nothing extra to add.
func respondList(w http.ResponseWriter, r *http.Request, data any, page PageMeta, extra map[string]any) {
	links := buildLinks(r, page)
	if h := encodeLinkHeader(links); h != "" {
		w.Header().Set("Link", h)
	}

	meta := map[string]any{
		"total":  page.Total,
		"limit":  page.Limit,
		"offset": page.Offset,
	}
	if len(links) > 0 {
		linkMap := make(map[string]string, len(links))
		for _, l := range links {
			linkMap[l.Rel] = l.URL
		}
		meta["links"] = linkMap
	}
	for k, v := range extra {
		meta[k] = v
	}
	encode.Write(w, r, http.StatusOK, envelope{Data: data, Meta: meta})
}

// linkRel is one entry in a RFC 8288 Link header.
type linkRel struct {
	Rel string
	URL string
}

func buildLinks(r *http.Request, p PageMeta) []linkRel {
	if p.Limit <= 0 {
		return nil
	}
	out := make([]linkRel, 0, 4)
	out = append(out, linkRel{Rel: "self", URL: pageURL(r, p.Limit, p.Offset)})
	if p.Offset+p.Limit < p.Total {
		out = append(out, linkRel{Rel: "next", URL: pageURL(r, p.Limit, p.Offset+p.Limit)})
	}
	if p.Offset > 0 {
		prev := p.Offset - p.Limit
		if prev < 0 {
			prev = 0
		}
		out = append(out, linkRel{Rel: "prev", URL: pageURL(r, p.Limit, prev)})
	}
	if p.Total > 0 {
		// last page = the largest offset that is a multiple of limit and <= total-1
		last := ((p.Total - 1) / p.Limit) * p.Limit
		if last != p.Offset {
			out = append(out, linkRel{Rel: "last", URL: pageURL(r, p.Limit, last)})
		}
	}
	return out
}

// pageURL builds a URL identical to r but with `limit` and `offset` overridden.
// Other query params are preserved so include/text/etc. carry across pagination.
func pageURL(r *http.Request, limit, offset int) string {
	u := *r.URL
	q := u.Query()
	q.Set("limit", itoa(limit))
	q.Set("offset", itoa(offset))
	u.RawQuery = q.Encode()
	// We deliberately omit scheme+host: clients use it relative to their
	// existing base URL. Echoing absolute URLs would force us to trust
	// X-Forwarded-* headers which is risky behind a CDN.
	return u.RequestURI()
}

func encodeLinkHeader(links []linkRel) string {
	if len(links) == 0 {
		return ""
	}
	var b strings.Builder
	for i, l := range links {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('<')
		b.WriteString(l.URL)
		b.WriteString(`>; rel="`)
		b.WriteString(l.Rel)
		b.WriteByte('"')
	}
	return b.String()
}

func itoa(n int) string {
	// strconv.Itoa via local alias to avoid an extra import line for one call.
	if n == 0 {
		return "0"
	}
	const digits = "0123456789"
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = digits[n%10]
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// errorBody is the error-side wire shape.
type errorBody struct {
	Error errorPayload `json:"error"`
}

// errorPayload — request id is exposed via the `X-Request-Id` response
// header (set by the RequestID middleware) AND echoed into the body so
// clients with structured logging don't have to read both.
//
// `Code` is the canonical machine-readable identifier (preferred). `Type`
// is the same value, kept for v2 clients that already index on it.
type errorPayload struct {
	Status    int          `json:"status"`
	Code      string       `json:"code"`
	Type      string       `json:"type"` // alias of Code; do not remove
	Title     string       `json:"title"`
	Detail    string       `json:"detail,omitempty"`
	Errors    []FieldError `json:"errors,omitempty"`
	DocURL    string       `json:"doc_url,omitempty"`
	RequestID string       `json:"request_id,omitempty"`
}

// FieldError describes one failure in a multi-field validation context
// (e.g. POST /v3/verses:batch with multiple invalid ids).
type FieldError struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// docURLPrefix is where doc_url values point. Empty disables the field.
// Set via SetDocURLPrefix at startup if you want to enable doc cross-links.
var docURLPrefix string

// SetDocURLPrefix enables the `doc_url` field on error responses by
// joining `prefix + "#" + code`. Pass "" to disable.
func SetDocURLPrefix(prefix string) { docURLPrefix = strings.TrimRight(prefix, "/#") }

func respondError(w http.ResponseWriter, r *http.Request, status int, code, title, detail string) {
	respondErrorWith(w, r, status, code, title, detail, nil)
}

func respondErrorWith(w http.ResponseWriter, r *http.Request, status int, code, title, detail string, errs []FieldError) {
	body := errorPayload{
		Status:    status,
		Code:      code,
		Type:      code, // alias
		Title:     title,
		Detail:    detail,
		Errors:    errs,
		RequestID: w.Header().Get("X-Request-Id"),
	}
	if docURLPrefix != "" && code != "" {
		body.DocURL = docURLPrefix + "#" + code
	}
	encode.Write(w, r, status, errorBody{Error: body})
}

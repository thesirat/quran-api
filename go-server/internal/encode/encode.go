// Package encode does content negotiation between JSON / MessagePack /
// Protobuf for v2 responses. JSON is the default; the others are opt-in via
// `Accept` header or `?format=`.
package encode

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/vmihailenco/msgpack/v5"
)

// Format is the chosen wire format.
type Format int

const (
	FormatJSON Format = iota
	FormatMsgpack
)

func (f Format) ContentType() string {
	switch f {
	case FormatMsgpack:
		return "application/msgpack"
	default:
		return "application/json; charset=utf-8"
	}
}

// Negotiate picks a format from `?format=` or Accept header.
func Negotiate(r *http.Request) Format {
	q := strings.ToLower(r.URL.Query().Get("format"))
	switch q {
	case "msgpack", "messagepack":
		return FormatMsgpack
	case "json":
		return FormatJSON
	}
	accept := r.Header.Get("Accept")
	if strings.Contains(accept, "application/msgpack") {
		return FormatMsgpack
	}
	return FormatJSON
}

// Write marshals v in the chosen format and writes a complete response.
func Write(w http.ResponseWriter, r *http.Request, status int, v any) {
	f := Negotiate(r)
	w.Header().Set("Content-Type", f.ContentType())
	w.Header().Set("Vary", "Accept")
	w.WriteHeader(status)

	switch f {
	case FormatMsgpack:
		_ = msgpack.NewEncoder(w).Encode(v)
	default:
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(v)
	}
}

// WriteJSON forces JSON regardless of negotiation (used by /v1 compat).
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

package middleware

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	kgzip "github.com/klauspost/compress/gzip"
)

func TestNegotiateEncoding(t *testing.T) {
	cases := []struct {
		header string
		want   string
	}{
		{"", ""},
		{"identity", ""},
		{"gzip", "gzip"},
		{"br", "br"},
		{"gzip, br", "br"},
		{"br, gzip", "br"},
		{"br;q=0.5, gzip", "br"}, // we prefer br even at lower q (simple priority)
		{"br;q=0, gzip", "gzip"}, // q=0 excludes
		{"br;q=0, gzip;q=0", ""},
		{"*", "br"},
		{"deflate, identity", ""},
		{"GZIP", "gzip"},                    // case-insensitive token
		{"  br ; q=1.0 , gzip ", "br"},      // whitespace tolerance
		{"zstd, gzip", "gzip"},              // unknown token ignored, falls back
		{"br;q=0.001, gzip;q=0.002", "br"},  // both >0, prefer br
	}
	for _, c := range cases {
		got := negotiateEncoding(c.header)
		if got != c.want {
			t.Errorf("negotiateEncoding(%q) = %q, want %q", c.header, got, c.want)
		}
	}
}

func TestCompressMiddleware(t *testing.T) {
	body := strings.Repeat("بِسْمِ اللَّهِ الرَّحْمَٰنِ الرَّحِيمِ ", 200) // ~8KB Arabic, repetitive — compresses well

	handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, body)
	}))

	cases := []struct {
		name        string
		acceptEnc   string
		wantEnc     string
		decompress  func([]byte) ([]byte, error)
	}{
		{"none", "", "", nil},
		{"identity-only", "identity", "", nil},
		{"gzip-only", "gzip", "gzip", decompressGzip},
		{"br-only", "br", "br", decompressBrotli},
		{"both-prefers-br", "gzip, br", "br", decompressBrotli},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			if c.acceptEnc != "" {
				req.Header.Set("Accept-Encoding", c.acceptEnc)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			gotEnc := rec.Header().Get("Content-Encoding")
			if gotEnc != c.wantEnc {
				t.Fatalf("Content-Encoding = %q, want %q", gotEnc, c.wantEnc)
			}

			if c.wantEnc == "" {
				if rec.Body.String() != body {
					t.Fatal("identity body mismatch")
				}
				if rec.Header().Get("Vary") != "" {
					// Vary should only be set when we actually compressed.
					t.Errorf("Vary should be unset for identity, got %q", rec.Header().Get("Vary"))
				}
				return
			}

			if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
				t.Errorf("Vary missing Accept-Encoding: %q", rec.Header().Get("Vary"))
			}

			compressed := rec.Body.Bytes()
			if len(compressed) >= len(body) {
				t.Errorf("compressed (%d) not smaller than raw (%d)", len(compressed), len(body))
			}

			plain, err := c.decompress(compressed)
			if err != nil {
				t.Fatalf("decompress: %v", err)
			}
			if !bytes.Equal(plain, []byte(body)) {
				t.Fatal("round-trip body mismatch")
			}
		})
	}
}

func TestCompressPreservesVaryAfterHandlerSet(t *testing.T) {
	// Simulates encode.Write doing Header().Set("Vary", "Accept") after
	// our middleware Add'd Accept-Encoding. We must end up with both.
	handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Vary", "Accept") // clobbers Accept-Encoding
		w.WriteHeader(200)
		_, _ = io.WriteString(w, strings.Repeat("x", 200))
	}))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	got := rec.Header().Values("Vary")
	hasAccept, hasAcceptEnc := false, false
	for _, v := range got {
		for _, t := range strings.Split(v, ",") {
			switch strings.TrimSpace(t) {
			case "Accept":
				hasAccept = true
			case "Accept-Encoding":
				hasAcceptEnc = true
			}
		}
	}
	if !hasAccept || !hasAcceptEnc {
		t.Errorf("Vary missing entries: got %q (Accept=%v, Accept-Encoding=%v)", got, hasAccept, hasAcceptEnc)
	}
}

func TestCompressDropsContentLength(t *testing.T) {
	handler := Compress(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "9999") // wrong post-compression
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "hello world hello world hello world")
	}))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Content-Length"); got != "" {
		t.Errorf("Content-Length should be dropped, got %q", got)
	}
}

func decompressGzip(b []byte) ([]byte, error) {
	r, err := kgzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func decompressBrotli(b []byte) ([]byte, error) {
	return io.ReadAll(brotli.NewReader(bytes.NewReader(b)))
}

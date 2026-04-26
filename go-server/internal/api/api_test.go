package api

import (
	"net/http/httptest"
	"testing"
)

func TestFlightKeyCanonicalisation(t *testing.T) {
	cases := []struct {
		name     string
		urlA     string
		urlB     string
		wantSame bool
	}{
		{"identical", "/v2/surah/2/verses?limit=10&offset=0", "/v2/surah/2/verses?limit=10&offset=0", true},
		{"reordered", "/v2/surah/2/verses?limit=10&offset=0", "/v2/surah/2/verses?offset=0&limit=10", true},
		{"different-path", "/v2/surah/2/verses", "/v2/surah/3/verses", false},
		{"different-value", "/v2/surah/2/verses?limit=10", "/v2/surah/2/verses?limit=20", false},
		{"presence-of-key", "/v2/surah/2/verses", "/v2/surah/2/verses?limit=10", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ka := flightKey(httptest.NewRequest("GET", c.urlA, nil))
			kb := flightKey(httptest.NewRequest("GET", c.urlB, nil))
			same := ka == kb
			if same != c.wantSame {
				t.Errorf("flightKey(%q)=%q vs flightKey(%q)=%q: same=%v, want %v",
					c.urlA, ka, c.urlB, kb, same, c.wantSame)
			}
		})
	}
}


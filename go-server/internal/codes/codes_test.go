package codes

import "testing"

func TestVerseIDRoundTrip(t *testing.T) {
	cases := []struct {
		key  string
		want VerseID
	}{
		{"1:1", 1001},
		{"2:255", 2255},
		{"114:6", 114006},
	}
	for _, c := range cases {
		got, err := ParseVerseKey(c.key)
		if err != nil {
			t.Fatalf("%s: %v", c.key, err)
		}
		if got != c.want {
			t.Fatalf("%s: got %d, want %d", c.key, got, c.want)
		}
		if got.Key() != c.key {
			t.Fatalf("%s: round-trip key mismatch %q", c.key, got.Key())
		}
	}
}

func TestVerseIDRejects(t *testing.T) {
	bad := []string{"", ":", "0:0", "115:1", "1:0", "abc", "1:abc"}
	for _, k := range bad {
		if _, err := ParseVerseKey(k); err == nil {
			t.Fatalf("expected error for %q", k)
		}
	}
}

func TestParseBareID(t *testing.T) {
	v, err := ParseVerseKey("2255")
	if err != nil || v != 2255 {
		t.Fatalf("got (%d, %v)", v, err)
	}
}

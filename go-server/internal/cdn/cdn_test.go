package cdn

import "testing"

func TestStaticallyURL(t *testing.T) {
	s := NewStatically(StaticallyConfig{Owner: "vendelieu", Repo: "quran-api", Ref: "main"})
	got := s.FontURL("238", "p1.woff2")
	want := "https://cdn.statically.io/gh/vendelieu/quran-api/main/data/fonts/238/p1.woff2"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestStaticallyURLNested(t *testing.T) {
	s := NewStatically(StaticallyConfig{Owner: "vendelieu", Repo: "quran-api"})
	got := s.FontURL("249", "regular/p10.woff2")
	want := "https://cdn.statically.io/gh/vendelieu/quran-api/main/data/fonts/249/regular/p10.woff2"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestStaticallyURLEscapes(t *testing.T) {
	s := NewStatically(StaticallyConfig{Owner: "v en", Repo: "quran api"})
	got := s.FontURL("a b", "x y.ttf")
	want := "https://cdn.statically.io/gh/v%20en/quran%20api/main/data/fonts/a%20b/x%20y.ttf"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestNewStaticallyMissingFields(t *testing.T) {
	if NewStatically(StaticallyConfig{Owner: "x"}) != nil {
		t.Fatal("expected nil when repo missing")
	}
	if NewStatically(StaticallyConfig{Repo: "y"}) != nil {
		t.Fatal("expected nil when owner missing")
	}
}

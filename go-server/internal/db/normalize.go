package db

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// NormalizeQuery returns its argument NFKD-decomposed with all combining
// marks stripped. Identical semantics to the Python `_normalize_arabic`
// helper in scripts/build_db/build_core.py — the indexed `uthmani_search`
// column is populated with this same transform, so applying it on both sides
// keeps query intent and indexed tokens aligned.
//
//   - Combining marks (Arabic harakat, Hebrew points, etc.) → dropped.
//   - Presentation-form ligatures (U+FB50..U+FEFF) → decomposed to base
//     letter sequence by NFKD.
//   - ASCII / Latin / digits → unchanged.
//
// Empty input yields empty output.
func NormalizeQuery(s string) string {
	if s == "" {
		return s
	}
	decomposed := norm.NFKD.String(s)
	var b strings.Builder
	b.Grow(len(decomposed))
	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

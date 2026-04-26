// Package codes holds canonical id helpers and small enums shared across the
// API. Keeping them centralised keeps the SQL schema (build_db.py) and the Go
// runtime in sync.
package codes

import (
	"errors"
	"strconv"
	"strings"
)

// VerseID is the canonical identifier: surah*1000 + ayah.
//
// 18 bits, monotonic, sortable by recitation order. The same convention is
// produced by scripts/build_db/common.py:verse_id().
type VerseID int

// MakeVerseID composes a verse id from its (surah, ayah) parts.
func MakeVerseID(surah, ayah int) VerseID { return VerseID(surah*1000 + ayah) }

// SurahAyah destructures a verse id back to (surah, ayah).
func (v VerseID) SurahAyah() (int, int) { return int(v) / 1000, int(v) % 1000 }

// Key returns the canonical "surah:ayah" string form.
func (v VerseID) Key() string {
	s, a := v.SurahAyah()
	return strconv.Itoa(s) + ":" + strconv.Itoa(a)
}

// ParseVerseKey accepts "surah:ayah" or a bare integer id.
func ParseVerseKey(s string) (VerseID, error) {
	if s == "" {
		return 0, errors.New("empty verse key")
	}
	if !strings.Contains(s, ":") {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1001 || n > 114999 {
			return 0, errors.New("invalid verse id")
		}
		return VerseID(n), nil
	}
	parts := strings.SplitN(s, ":", 2)
	if len(parts) != 2 {
		return 0, errors.New("expected surah:ayah")
	}
	su, err := strconv.Atoi(parts[0])
	if err != nil || su < 1 || su > 114 {
		return 0, errors.New("invalid surah")
	}
	ay, err := strconv.Atoi(parts[1])
	if err != nil || ay < 1 || ay > 999 {
		return 0, errors.New("invalid ayah")
	}
	return MakeVerseID(su, ay), nil
}

// Sajdah marker stored as a small enum int in the DB.
type Sajdah int

const (
	SajdahNone        Sajdah = 0
	SajdahObligatory  Sajdah = 1
	SajdahRecommended Sajdah = 2
)

// String renders the lowercase wire form ("obligatory" / "recommended").
func (s Sajdah) String() string {
	switch s {
	case SajdahObligatory:
		return "obligatory"
	case SajdahRecommended:
		return "recommended"
	default:
		return ""
	}
}

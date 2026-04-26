// Package api — request-projection parsers.
//
// `?include=` controls which sibling resources are embedded in a verse
// payload. `?text=` controls which script columns are returned. Both
// accept comma-separated lists and may be repeated. Unknown tokens are
// ignored — never an error — so old clients survive new tokens.
//
// Grammar:
//
//	include = (token (',' token)*)+
//	token   = simple | tagged
//	simple  = 'words' | 'morphology' | 'themes' | 'similar' | 'mutashabihat'
//	tagged  = ('translation' | 'tafsir' | 'audio' | 'transliteration') ':' value
//
//	text    = 'uthmani' | 'simple' | 'indopak' | 'tajweed' | 'qpc_hafs'
//	        | 'all' | 'none'
package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/vendelieu/quran-api/internal/db"
)

// includeSpec is the resolved set of optional embeds the caller asked for.
// Empty values mean "skip that include entirely". Repeats are de-duplicated
// so `?include=translation:131,translation:131` does not double-fetch.
type includeSpec struct {
	Words            bool
	Morphology       bool
	Themes           bool
	Similar          bool
	Mutashabihat    bool
	Translations     []int
	Tafsirs          []int
	Audios           []int
	Transliterations []string
}

// any returns true if at least one include token was set. Useful for caps.
func (s includeSpec) any() bool {
	return s.Words || s.Morphology || s.Themes || s.Similar || s.Mutashabihat ||
		len(s.Translations) > 0 || len(s.Tafsirs) > 0 ||
		len(s.Audios) > 0 || len(s.Transliterations) > 0
}

// textSpec is the resolved set of script columns to emit for verse text.
// At least one field is true unless `none` was requested.
type textSpec struct {
	Uthmani bool
	Simple  bool
	Indopak bool
	Tajweed bool
	QpcHafs bool
	None    bool // ?text=none — drop the text block entirely
}

// defaultTextSpec is what callers get when `?text=` is omitted: Uthmani only.
// Callers wanting the legacy "all five scripts" behavior must pass `?text=all`.
func defaultTextSpec() textSpec { return textSpec{Uthmani: true} }

func parseTextSpec(r *http.Request) textSpec {
	raw := r.URL.Query()["text"]
	if len(raw) == 0 {
		return defaultTextSpec()
	}
	var ts textSpec
	for _, v := range raw {
		for _, tok := range strings.Split(v, ",") {
			switch strings.TrimSpace(strings.ToLower(tok)) {
			case "uthmani":
				ts.Uthmani = true
			case "simple":
				ts.Simple = true
			case "indopak":
				ts.Indopak = true
			case "tajweed":
				ts.Tajweed = true
			case "qpc_hafs", "qpchafs":
				ts.QpcHafs = true
			case "all":
				ts.Uthmani, ts.Simple, ts.Indopak, ts.Tajweed, ts.QpcHafs = true, true, true, true, true
			case "none":
				ts.None = true
			}
		}
	}
	if ts.None {
		// `none` overrides anything else. Caller-friendly: a typo of
		// `?text=none,uthmani` still drops the block.
		return textSpec{None: true}
	}
	if !ts.Uthmani && !ts.Simple && !ts.Indopak && !ts.Tajweed && !ts.QpcHafs {
		return defaultTextSpec()
	}
	return ts
}

func parseIncludeSpec(r *http.Request) includeSpec {
	var spec includeSpec
	q := r.URL.Query()
	for _, v := range q["include"] {
		for _, tok := range strings.Split(v, ",") {
			parseIncludeToken(strings.TrimSpace(strings.ToLower(tok)), &spec)
		}
	}

	// Structured aliases (v3-friendly; works on v2 too — additive).
	// `?translations=131,20` is equivalent to `?include=translations:131,translations:20`
	// but reads better and is trivially codegen-friendly.
	for _, v := range q["translations"] {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(tok)
			if id, err := strconv.Atoi(tok); err == nil && id > 0 {
				spec.Translations = append(spec.Translations, id)
			}
		}
	}
	for _, v := range q["tafsirs"] {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(tok)
			if id, err := strconv.Atoi(tok); err == nil && id > 0 {
				spec.Tafsirs = append(spec.Tafsirs, id)
			}
		}
	}
	for _, v := range q["audio"] {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(tok)
			if id, err := strconv.Atoi(tok); err == nil && id > 0 {
				spec.Audios = append(spec.Audios, id)
			}
		}
	}
	for _, v := range q["transliterations"] {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(tok)
			if tok != "" {
				spec.Transliterations = append(spec.Transliterations, tok)
			}
		}
	}

	// Boolean flags for the simple includes — same idea as the legacy
	// `?words=true` alias below, but exposed for every simple include so
	// clients don't have to learn the colon grammar at all.
	if isTruthy(q.Get("themes")) {
		spec.Themes = true
	}
	if isTruthy(q.Get("similar")) {
		spec.Similar = true
	}
	if isTruthy(q.Get("mutashabihat")) {
		spec.Mutashabihat = true
	}

	// Legacy aliases — `?words=true` / `?morphology=true` predate ?include=
	// and are still in docs. Keep them working forever.
	if isTruthy(q.Get("words")) {
		spec.Words = true
	}
	if isTruthy(q.Get("morphology")) {
		spec.Morphology = true
	}
	dedupInts(&spec.Translations)
	dedupInts(&spec.Tafsirs)
	dedupInts(&spec.Audios)
	dedupStrs(&spec.Transliterations)
	return spec
}

func isTruthy(s string) bool {
	switch strings.ToLower(s) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func parseIncludeToken(tok string, spec *includeSpec) {
	if tok == "" {
		return
	}
	if i := strings.IndexByte(tok, ':'); i > 0 {
		key, val := tok[:i], tok[i+1:]
		if val == "" {
			return
		}
		switch key {
		case "translation", "translations":
			if id, err := strconv.Atoi(val); err == nil && id > 0 {
				spec.Translations = append(spec.Translations, id)
			}
		case "tafsir", "tafsirs":
			if id, err := strconv.Atoi(val); err == nil && id > 0 {
				spec.Tafsirs = append(spec.Tafsirs, id)
			}
		case "audio", "audios", "recitation":
			if id, err := strconv.Atoi(val); err == nil && id > 0 {
				spec.Audios = append(spec.Audios, id)
			}
		case "transliteration":
			spec.Transliterations = append(spec.Transliterations, val)
		}
		return
	}
	switch tok {
	case "words":
		spec.Words = true
	case "morphology":
		spec.Morphology = true
	case "themes":
		spec.Themes = true
	case "similar":
		spec.Similar = true
	case "mutashabihat":
		spec.Mutashabihat = true
	}
}

func dedupInts(s *[]int) {
	if len(*s) < 2 {
		return
	}
	seen := make(map[int]struct{}, len(*s))
	out := (*s)[:0]
	for _, v := range *s {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	*s = out
}

// applyTextSpec returns the verse-text payload trimmed to the requested
// scripts. Returns nil when `?text=none`, so the JSON encoder omits the
// `text` block entirely (`omitempty` on VerseFull.Text).
func applyTextSpec(t db.VerseTexts, ts textSpec) *db.VerseTexts {
	if ts.None {
		return nil
	}
	if !ts.Uthmani {
		t.Uthmani = nil
	}
	if !ts.Simple {
		t.Simple = nil
	}
	if !ts.Indopak {
		t.Indopak = nil
	}
	if !ts.Tajweed {
		t.Tajweed = nil
	}
	if !ts.QpcHafs {
		t.QpcHafs = nil
	}
	return &t
}

// applyHitTextSpec mutates a search Hit to drop script columns the caller
// did not ask for. Tajweed and code_v* are not present on hits — they're
// rendering metadata, not searchable text.
func applyHitTextSpec(h *db.Hit, ts textSpec) {
	if ts.None || !ts.Uthmani {
		h.Uthmani = nil
	}
	if ts.None || !ts.Simple {
		h.Simple = nil
	}
	if ts.None || !ts.Indopak {
		h.Indopak = nil
	}
	if ts.None || !ts.QpcHafs {
		h.QpcHafs = nil
	}
}

// applyWordTextSpec mutates each word in-place to drop unrequested scripts.
// `code_v1` / `code_v2` (mushaf glyph codes) and `pause_mark` are not text
// fields and are unaffected.
func applyWordTextSpec(words []db.Word, ts textSpec) {
	for i := range words {
		if ts.None || !ts.Uthmani {
			words[i].Uthmani = nil
		}
		if ts.None || !ts.Simple {
			words[i].Simple = nil
		}
		if ts.None || !ts.Indopak {
			words[i].Indopak = nil
		}
		if ts.None || !ts.Tajweed {
			words[i].Tajweed = nil
		}
		if ts.None || !ts.QpcHafs {
			words[i].QpcHafs = nil
		}
	}
}

func dedupStrs(s *[]string) {
	if len(*s) < 2 {
		return
	}
	seen := make(map[string]struct{}, len(*s))
	out := (*s)[:0]
	for _, v := range *s {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	*s = out
}

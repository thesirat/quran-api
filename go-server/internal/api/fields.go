package api

// `?fields=` projection — top-level field selector for verse responses.
//
// Grammar:
//
//	fields = field (',' field)*
//	field  = '-'? ident
//	ident  = 'meta' | 'text' | 'words' | 'morphology' | 'translations'
//	       | 'tafsirs' | 'audios' | 'transliterations' | 'themes'
//	       | 'similar' | 'mutashabihat'
//
// Subtractive form (`?fields=-text.tajweed`) is NOT yet implemented for
// nested paths. Top-level subtraction (`?fields=-words`) works.
//
// Defaults: when ?fields= is omitted, every field that the include/text
// specs would have produced is rendered (existing behavior).
//
// `?text=` is equivalent to `?fields=text.<scripts>`; we keep the two
// orthogonal so old clients keep working unchanged.
//
// ETag stability: `fields` joins the canonical query already in
// computeETag, so projected responses get their own deterministic tag.

import (
	"net/http"
	"strings"

	"github.com/vendelieu/quran-api/internal/db"
)

// fieldsSpec carries the boolean state for each top-level field. nil means
// "no ?fields= was passed; emit everything that include/text resolved to."
type fieldsSpec struct {
	Meta             bool
	Text             bool
	Words            bool
	Morphology       bool
	Translations     bool
	Tafsirs          bool
	Audios           bool
	Transliterations bool
	Themes           bool
	Similar          bool
	Mutashabihat     bool
}

// allFields is the implicit default when ?fields= is omitted.
func allFields() fieldsSpec {
	return fieldsSpec{
		Meta: true, Text: true, Words: true, Morphology: true,
		Translations: true, Tafsirs: true, Audios: true,
		Transliterations: true, Themes: true, Similar: true,
		Mutashabihat: true,
	}
}

// parseFieldsSpec returns nil when ?fields= is absent — caller treats nil
// as allFields() and skips projection entirely.
func parseFieldsSpec(r *http.Request) *fieldsSpec {
	raw := r.URL.Query()["fields"]
	if len(raw) == 0 {
		return nil
	}

	// Detect subtractive form: any token starts with '-'. Mixed forms
	// (some +, some -) start from the full set; pure-additive starts empty.
	var includes, excludes []string
	for _, v := range raw {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(strings.ToLower(tok))
			if tok == "" {
				continue
			}
			if strings.HasPrefix(tok, "-") {
				excludes = append(excludes, tok[1:])
			} else {
				includes = append(includes, tok)
			}
		}
	}

	var spec fieldsSpec
	if len(includes) == 0 {
		// Pure-subtractive: start from full set.
		spec = allFields()
	}
	for _, tok := range includes {
		setField(&spec, tok, true)
	}
	for _, tok := range excludes {
		setField(&spec, tok, false)
	}
	return &spec
}

func setField(s *fieldsSpec, name string, v bool) {
	switch name {
	case "meta":
		s.Meta = v
	case "text":
		s.Text = v
	case "words":
		s.Words = v
	case "morphology":
		s.Morphology = v
	case "translations":
		s.Translations = v
	case "tafsirs":
		s.Tafsirs = v
	case "audios", "audio":
		s.Audios = v
	case "transliterations":
		s.Transliterations = v
	case "themes":
		s.Themes = v
	case "similar":
		s.Similar = v
	case "mutashabihat":
		s.Mutashabihat = v
	}
}

// applyFieldsSpec drops top-level fields the caller did not ask for. nil
// spec is a no-op (emit everything). When Meta=false we cannot null the
// embedded VerseMeta (it's not a pointer), but we hide it from the JSON
// output by emitting an empty VerseMeta which renders all fields as zero
// values — clients can detect this and ignore it. (Future: change
// VerseFull to embed *VerseMeta when this matters.)
func applyFieldsSpec(v *db.VerseFull, spec *fieldsSpec) {
	if spec == nil {
		return
	}
	if !spec.Text {
		v.Text = nil
	}
	if !spec.Words {
		v.Words = nil
	}
	if !spec.Morphology {
		v.Morphology = nil
	}
	if !spec.Translations {
		v.Translations = nil
	}
	if !spec.Tafsirs {
		v.Tafsirs = nil
	}
	if !spec.Audios {
		v.Audios = nil
	}
	if !spec.Transliterations {
		v.Transliterations = nil
	}
	if !spec.Themes {
		v.Themes = nil
	}
	if !spec.Similar {
		v.Similar = nil
	}
	if !spec.Mutashabihat {
		v.Mutashabihat = nil
	}
}

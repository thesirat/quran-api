package api

// v3 routes — mounted alongside /v2. Handlers are reused from v2 wherever
// the wire shape is unchanged. Shape changes (search, random, catalogs,
// errors, fields/include grammar) live in dedicated v3 handlers added by
// later waves; this file only owns the routing skeleton.
//
// Constraints that must hold for every v3 route:
//   - URL → response is 1:1 per corpus_version (preserves the free ETag
//     middleware in internal/middleware/middleware.go).
//   - No write methods. The corpus is read-only.
//
// Backwards compatibility: v2 stays mounted indefinitely. There is no
// deprecation timeline.

import (
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/vendelieu/quran-api/internal/codes"
	"github.com/vendelieu/quran-api/internal/db"
	"github.com/vendelieu/quran-api/internal/encode"
)

// MountV3 attaches the /v3 routes onto r. Mount this on the same chi router
// where /v2 lives — they share middleware (RequestID, ETag, Compress, etc.).
func (s *Server) MountV3(r chi.Router) {
	// Spec — same OpenAPI document for now (v3 endpoints will be added to
	// the spec in Wave 2.12). Mounting a v3-prefixed copy keeps clients that
	// fetch /v3/openapi.* working from day one.
	s.MountSpec(r)

	r.Get("/health", s.health)

	// Verses — pluralized into a single namespace.
	r.Get("/verses", s.getVerses) // ?ids=  (existing batch, ≤100)
	r.Post("/verses:batch", s.v3VersesBatch)
	r.Get("/verses/random", s.v3RandomVerse)
	r.Get("/verses/{key}", s.getVerse)
	r.Get("/verses/{key}/next", s.getNeighborVerse(+1))
	r.Get("/verses/{key}/prev", s.getNeighborVerse(-1))
	r.Get("/verses/{key}/words", s.getVerseWords)
	r.Get("/verses/{key}/morphology", s.getVerseMorphology)
	r.Get("/verses/{key}/themes", s.getVerseThemes)
	r.Get("/verses/{key}/similar", s.getVerseSimilar)
	r.Get("/verses/{key}/mutashabihat", s.getVerseMutashabihat)

	// Single-resource sub-routes — pluralized path component.
	r.Get("/verses/{key}/translations/{tid}", s.getVerseTranslation)
	r.Get("/verses/{key}/tafsirs/{tid}", s.getVerseTafsir)
	r.Get("/verses/{key}/audio/{rid}", s.getVerseAudio)
	r.Get("/verses/{key}/transliterations/{lang}", s.getVerseTransliteration)

	// Surahs — already idiomatic in v2.
	r.Get("/surahs", s.listSurahs)
	r.Get("/surah/{id}", s.getSurah)
	r.Get("/surah/{id}/verses", s.getSurahVerses)
	r.Get("/surah/{id}/info", s.getSurahInfo)

	// Mushaf-structure ranges — collection nouns instead of /range/{field}/{n}.
	for _, field := range []string{"juz", "page", "hizb", "ruku", "manzil"} {
		r.Get("/"+field, s.listRangeBoundaries(field))
		r.Get("/"+field+"/{n}", s.getRangeBoundary(field))
		r.Get("/"+field+"/{n}/verses", s.getRangeVerses(field))
	}

	// Mushaf page → ordered words. {layout} is a forward-compat slot for
	// future multi-layout support (Indopak, Tajweed, etc.); the corpus
	// currently ships KFGQPC v4, accepted as the default.
	r.Get("/mushaf/{layout}/page/{n}", s.v3MushafPage)
	r.Get("/mushaf/page/{n}", s.v3MushafPage) // shorthand for the default layout

	r.Get("/search", s.v3Search)

	r.Get("/word/{wid}", s.getWord)

	r.Get("/catalogs/translations", s.v3CatalogTranslations)
	r.Get("/catalogs/tafsirs", s.v3CatalogTafsirs)
	r.Get("/catalogs/recitations", s.v3CatalogRecitations)
	r.Get("/catalogs/transliterations", s.v3CatalogTransliterations)
	r.Get("/catalogs/surah-info-langs", s.v3CatalogSurahInfoLangs)

	// Fonts — /fonts and /fonts/{id} kept; the per-file 302 (/fonts/{id}/{filename})
	// is dropped in v3. The catalog already includes per-file URLs, so the
	// redirect-only route was technical debt.
	r.Get("/fonts", s.listFonts)
	r.Get("/fonts/{id}", s.getFont)
}

// ---------------------------------------------------------------------------
// v3 range handlers
// ---------------------------------------------------------------------------

// getRangeVerses returns a closure equivalent to v2's getRange, but with
// `field` baked in via the route mount. URL pattern: /{field}/{n}/verses.
func (s *Server) getRangeVerses(field string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n, err := parseInt(chi.URLParam(r, "n"), 1, 999)
		if err != nil {
			s.badRequest(w, r, "invalid_param", "invalid n")
			return
		}
		rows, err := s.DB.ListVersesByRange(r.Context(), field, n)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		page := PageMeta{Total: len(rows), Limit: len(rows), Offset: 0}
		extra := map[string]any{"field": field, "n": n}
		if len(rows) > 0 && encode.Negotiate(r) == encode.FormatJSON {
			streamVerses(w, r, rows, page, extra, 32, func(chunk []db.VerseMeta) ([]db.VerseFull, error) {
				return s.batchVerses(r, chunk)
			})
			return
		}
		full, err := s.batchVerses(r, rows)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		respondList(w, r, full, page, extra)
	}
}

// listRangeBoundaries returns one summary per unit value (e.g. all 30 juz).
//
// Reads are served from the Range cache once warm — this hits DB at most
// rangeMax[field] times across the process lifetime.
func (s *Server) listRangeBoundaries(field string) http.HandlerFunc {
	max, ok := rangeMax[field]
	if !ok {
		return func(w http.ResponseWriter, r *http.Request) {
			s.internal(w, r, errors.New("unknown range field: "+field))
		}
	}
	return func(w http.ResponseWriter, r *http.Request) {
		out := make([]rangeBoundary, 0, max)
		for n := 1; n <= max; n++ {
			rows, err := s.DB.ListVersesByRange(r.Context(), field, n)
			if err != nil {
				s.internal(w, r, err)
				return
			}
			b, ok := boundaryFromMetas(field, n, rows)
			if !ok {
				continue
			}
			out = append(out, b)
		}
		respond(w, r, http.StatusOK, out, map[string]any{
			"total": len(out),
			"field": field,
		})
	}
}

// getRangeBoundary returns boundary metadata for one unit value.
func (s *Server) getRangeBoundary(field string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n, err := parseInt(chi.URLParam(r, "n"), 1, 999)
		if err != nil {
			s.badRequest(w, r, "invalid_param", "invalid n")
			return
		}
		rows, err := s.DB.ListVersesByRange(r.Context(), field, n)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		b, ok := boundaryFromMetas(field, n, rows)
		if !ok {
			s.notFound(w, r, "not_found", field+" not found")
			return
		}
		respond(w, r, http.StatusOK, b, nil)
	}
}

// rangeMax is the inclusive upper bound for each mushaf-structure unit.
// Used by listRangeBoundaries to enumerate without an extra DB call.
var rangeMax = map[string]int{
	"juz":    30,
	"page":   604,
	"hizb":   60,
	"ruku":   556, // canonical count varies by source; this is the upper bound
	"manzil": 7,
}

// rangeBoundary is the shape returned by /{field}/{n} and /{field}.
type rangeBoundary struct {
	Field         string `json:"field"`
	N             int    `json:"n"`
	FirstVerseKey string `json:"first_verse_key"`
	LastVerseKey  string `json:"last_verse_key"`
	VerseCount    int    `json:"verse_count"`
	SurahIDs      []int  `json:"surah_ids"`
}

// ---------------------------------------------------------------------------
// v3 mushaf page — words on a printed mushaf page in line+verse+position
// order. The natural unit for a "Quran reader" UI: render line by line,
// each line carrying a few words from possibly multiple verses.
//
// Response shape:
//
//	{
//	  data: {
//	    layout: "kfgqpc-v4",
//	    page: 1,
//	    line_count: 7,
//	    words: [
//	      { word_id, verse_id, verse_key, position, line, ...scripts },
//	      ...
//	    ],
//	    lines: [                    // grouping helper for renderers
//	      { line: 1, word_ids: [...], verse_keys: [...] },
//	      ...
//	    ]
//	  }
//	}
// ---------------------------------------------------------------------------

const defaultMushafLayout = "kfgqpc-v4"

type mushafLine struct {
	Line       int      `json:"line"`
	WordIDs    []int    `json:"word_ids"`
	VerseKeys  []string `json:"verse_keys"`
	WordCount  int      `json:"word_count"`
}

type mushafPagePayload struct {
	Layout    string       `json:"layout"`
	Page      int          `json:"page"`
	LineCount int          `json:"line_count"`
	Words     []db.Word    `json:"words"`
	Lines     []mushafLine `json:"lines"`
}

func (s *Server) v3MushafPage(w http.ResponseWriter, r *http.Request) {
	layout := chi.URLParam(r, "layout")
	if layout == "" {
		layout = defaultMushafLayout
	}
	// Only the default layout exists in the corpus today. Reject unknowns
	// instead of silently returning the default — keeps clients honest.
	if layout != defaultMushafLayout {
		s.notFound(w, r, "unknown_layout", "no such mushaf layout")
		return
	}
	n, err := parseInt(chi.URLParam(r, "n"), 1, 999)
	if err != nil {
		s.badRequest(w, r, "invalid_param", "invalid page number")
		return
	}
	words, err := s.DB.ListWordsForPage(r.Context(), n)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if len(words) == 0 {
		s.notFound(w, r, "not_found", "page not found")
		return
	}

	// Bucket by line for the renderer-friendly secondary view.
	lineIdx := map[int]*mushafLine{}
	lineOrder := []int{}
	for _, wd := range words {
		ln := 0
		if wd.Line != nil {
			ln = *wd.Line
		}
		bucket, ok := lineIdx[ln]
		if !ok {
			bucket = &mushafLine{Line: ln}
			lineIdx[ln] = bucket
			lineOrder = append(lineOrder, ln)
		}
		bucket.WordIDs = append(bucket.WordIDs, wd.WordID)
		bucket.WordCount++
		key := codes.VerseID(wd.VerseID).Key()
		if len(bucket.VerseKeys) == 0 || bucket.VerseKeys[len(bucket.VerseKeys)-1] != key {
			bucket.VerseKeys = append(bucket.VerseKeys, key)
		}
	}
	lines := make([]mushafLine, 0, len(lineOrder))
	for _, ln := range lineOrder {
		lines = append(lines, *lineIdx[ln])
	}

	respond(w, r, http.StatusOK, mushafPagePayload{
		Layout:    layout,
		Page:      n,
		LineCount: len(lines),
		Words:     words,
		Lines:     lines,
	}, nil)
}

// ---------------------------------------------------------------------------
// v3 batch — POST endpoint for >100 verse ids (study sheets, custom
// collections). Body shape:
//
//	{
//	  "ids":     ["2:255", "1:1", ... ≤1000],
//	  "include": ["translations:131"],   // same grammar as ?include=
//	  "fields":  ["meta", "text.uthmani"] // accepted but currently ignored;
//	                                       // hooked up by Wave 2.2's projector
//	}
//
// IMPORTANT: POST is not CDN-cacheable. For cacheable bulk reads, prefer
// the GET range endpoints (/v3/juz/{n}/verses, /v3/page/{n}/verses, etc.).
// The middleware also will not emit ETags on non-GET requests.
// ---------------------------------------------------------------------------

const maxVersesBatchPost = 1000

type versesBatchReq struct {
	IDs     []string `json:"ids"`
	Include []string `json:"include,omitempty"`
	Fields  []string `json:"fields,omitempty"`
}

func (s *Server) v3VersesBatch(w http.ResponseWriter, r *http.Request) {
	// Cap request body size as a defense in depth — even a 1000-id list is
	// well under 32 KB; anything larger is suspicious.
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	defer r.Body.Close()

	var req versesBatchReq
	if err := jsonDecodeStrict(r.Body, &req); err != nil {
		s.badRequest(w, r, "invalid_body", "request body must be valid JSON: "+err.Error())
		return
	}
	if len(req.IDs) == 0 {
		s.badRequest(w, r, "invalid_param", "ids is required and must contain at least one entry")
		return
	}
	if len(req.IDs) > maxVersesBatchPost {
		respondErrorWith(w, r, http.StatusBadRequest, "too_many_ids",
			"max ids exceeded",
			"limit is "+itoa(maxVersesBatchPost),
			[]FieldError{{Field: "ids", Code: "too_many", Message: "max " + itoa(maxVersesBatchPost)}})
		return
	}

	vids := make([]int, 0, len(req.IDs))
	seen := make(map[int]struct{}, len(req.IDs))
	var errs []FieldError
	for i, p := range req.IDs {
		key := strings.TrimSpace(p)
		if key == "" {
			continue
		}
		vid, err := codes.ParseVerseKey(key)
		if err != nil {
			errs = append(errs, FieldError{
				Field:   "ids[" + itoa(i) + "]",
				Code:    "invalid_key",
				Message: "invalid verse id: " + key,
			})
			continue
		}
		if _, dup := seen[int(vid)]; dup {
			continue
		}
		seen[int(vid)] = struct{}{}
		vids = append(vids, int(vid))
	}
	if len(errs) > 0 {
		respondErrorWith(w, r, http.StatusBadRequest, "invalid_ids",
			"one or more ids are invalid", "", errs)
		return
	}

	// Apply include from JSON body — the parser is keyed off the request
	// query, so encode the body's include[] back into a query for reuse.
	if len(req.Include) > 0 {
		q := r.URL.Query()
		q.Set("include", strings.Join(req.Include, ","))
		r.URL.RawQuery = q.Encode()
	}
	if len(req.Fields) > 0 {
		q := r.URL.Query()
		q.Set("fields", strings.Join(req.Fields, ","))
		r.URL.RawQuery = q.Encode()
	}

	metas, missing, err := s.DB.ListVerseMetaByIDs(r.Context(), vids)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	full, err := s.batchVerses(r, metas)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	missingKeys := make([]string, 0, len(missing))
	for _, id := range missing {
		missingKeys = append(missingKeys, codes.VerseID(id).Key())
	}
	meta := map[string]any{
		"total":     len(full),
		"requested": len(vids),
	}
	if len(missingKeys) > 0 {
		meta["missing"] = missingKeys
	}
	// POST → no ETag, no Link headers (single-shot batch). The handler is
	// otherwise the same shape as GET /v3/verses?ids=.
	w.Header().Set("Cache-Control", "no-store")
	respond(w, r, http.StatusOK, full, meta)
}

// jsonDecodeStrict rejects unknown fields so request typos surface early
// instead of silently ignoring them.
func jsonDecodeStrict(r io.Reader, v any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// ---------------------------------------------------------------------------
// v3 random verse — inline by default; ?seed= makes it deterministic +
// CDN-cacheable (verse-of-the-day pattern); ?redirect=1 keeps the v2
// 302 behaviour for callers that prefer it.
// ---------------------------------------------------------------------------

func (s *Server) v3RandomVerse(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	var vid codes.VerseID
	if seed := q.Get("seed"); seed != "" {
		// Deterministic per (corpus_version, seed) so daily VOTD URLs are
		// cacheable for as long as their seed remains constant.
		vid = seededVerseID(s.DB.CorpusVersion, seed)
	} else {
		v, err := s.DB.RandomVerseID(r.Context())
		if err != nil {
			s.internal(w, r, err)
			return
		}
		vid = v
	}

	if q.Get("redirect") == "1" {
		target := "/v3/verses/" + vid.Key()
		if r.URL.RawQuery != "" {
			// Strip redirect=1 from the target so we don't loop.
			q.Del("redirect")
			if encoded := q.Encode(); encoded != "" {
				target += "?" + encoded
			}
		}
		w.Header().Set("Location", target)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusFound)
		return
	}

	full, ok, err := s.buildVerse(r, vid)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if !ok {
		s.internal(w, r, errors.New("random verse vanished"))
		return
	}

	if q.Get("seed") == "" {
		// Truly random → uncacheable.
		w.Header().Set("Cache-Control", "no-store")
	}
	// Seeded path keeps the default Cache-Control middleware values, so the
	// CDN can cache the verse-of-the-day for the configured s-maxage.

	respond(w, r, http.StatusOK, full, nil)
}

// seededVerseID maps an arbitrary string seed to a deterministic verse_id
// in [1, 6236]. Mixed with corpus_version so a corpus update changes the
// rotation (which is what consumers want — never serve a verse that was
// removed in a sync).
func seededVerseID(corpusVersion, seed string) codes.VerseID {
	const totalVerses = 6236
	h := fnv.New64a()
	_, _ = h.Write([]byte(corpusVersion))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(seed))
	idx := int(h.Sum64() % totalVerses) // 0..6235
	// Convert linear index → (surah, ayah) → encoded verse_id. The mushaf
	// has variable surah lengths so we walk the surah lengths table.
	surahLengths := surahVerseCounts[:]
	for s, count := range surahLengths {
		if idx < count {
			return codes.VerseID((s+1)*1000 + idx + 1)
		}
		idx -= count
	}
	// Should be unreachable (sum of surah_verse_counts == 6236).
	return codes.VerseID(2255) // Ayatul Kursi as a sane fallback
}

// surahVerseCounts is the canonical mushaf verse count per surah (1..114).
// Hard-coded to avoid a startup query; verified against `verses_count`
// column in surahs table at corpus build time.
var surahVerseCounts = [...]int{
	7, 286, 200, 176, 120, 165, 206, 75, 129, 109,
	123, 111, 43, 52, 99, 128, 111, 110, 98, 135,
	112, 78, 118, 64, 77, 227, 93, 88, 69, 60,
	34, 30, 73, 54, 45, 83, 182, 88, 75, 85,
	54, 53, 89, 59, 37, 35, 38, 29, 18, 45,
	60, 49, 62, 55, 78, 96, 29, 22, 24, 13,
	14, 11, 11, 18, 12, 12, 30, 52, 52, 44,
	28, 28, 20, 56, 40, 31, 50, 40, 46, 42,
	29, 19, 36, 25, 22, 17, 19, 26, 30, 20,
	15, 21, 11, 8, 8, 19, 5, 8, 8, 11,
	11, 8, 3, 9, 5, 4, 7, 3, 6, 3,
	5, 4, 5, 6,
}

// ---------------------------------------------------------------------------
// v3 search — always returns {hits, verses} (no shape polymorphism).
// `verses` is an empty object when no embed was requested.
// ---------------------------------------------------------------------------

type v3SearchPayload struct {
	Hits   []db.Hit             `json:"hits"`
	Verses map[int]db.VerseFull `json:"verses"`
}

func (s *Server) v3Search(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		s.badRequest(w, r, "invalid_param", "q is required")
		return
	}
	mode := r.URL.Query().Get("type")
	if mode == "" {
		mode = "fts"
	}

	includeSpec := parseIncludeSpec(r)
	textSpec := parseTextSpec(r)
	defLimit, maxLimit := 50, 1000
	if includeSpec.any() {
		defLimit, maxLimit = 50, 50
	}
	limit, offset := parsePagination(r, defLimit, maxLimit)

	var (
		ids   []int
		total int
		err   error
	)
	switch mode {
	case "root":
		ids, total, err = s.DB.SearchByRoot(r.Context(), q, limit, offset)
	case "lemma":
		ids, total, err = s.DB.SearchByLemma(r.Context(), q, limit, offset)
	case "exact":
		ids, total, err = s.DB.SearchByExactArabicWord(r.Context(), q, limit, offset)
	case "fts":
		ids, total, err = s.DB.SearchFTS(r.Context(), q, limit, offset)
	case "gloss": // Wave 3.2: English-side morphology gloss
		ids, total, err = s.DB.SearchByGloss(r.Context(), q, limit, offset)
	case "translit": // Wave 3.2: transliterated text
		ids, total, err = s.DB.SearchByTranslit(r.Context(), q, limit, offset)
		// translit returns verse_ids directly; hits below operate on
		// word_ids via LookupHits, so synthesize one hit per verse.
		if err == nil {
			hitsList := make([]db.Hit, 0, len(ids))
			for _, vid := range ids {
				hitsList = append(hitsList, db.Hit{VerseID: vid})
			}
			s.respondTranslitHits(w, r, hitsList, total, limit, offset, q, mode, includeSpec, textSpec, start)
			return
		}
	default:
		s.badRequest(w, r, "invalid_param", "type must be one of: fts, root, lemma, exact, gloss, translit")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	hits, err := s.DB.LookupHits(r.Context(), ids)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	for i := range hits {
		applyHitTextSpec(&hits[i], textSpec)
	}
	if hits == nil {
		hits = []db.Hit{}
	}

	verses := map[int]db.VerseFull{}
	if includeSpec.any() && len(hits) > 0 {
		uniq := make([]int, 0, len(hits))
		seen := make(map[int]struct{}, len(hits))
		for _, h := range hits {
			if _, ok := seen[h.VerseID]; ok {
				continue
			}
			seen[h.VerseID] = struct{}{}
			uniq = append(uniq, h.VerseID)
		}
		metas, _, err := s.DB.ListVerseMetaByIDs(r.Context(), uniq)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		v, err, _ := s.flight.Do(flightKey(r), func() (any, error) {
			return s.resolveBatch(r.Context(), metas, includeSpec, textSpec)
		})
		if err != nil {
			s.internal(w, r, err)
			return
		}
		full := v.([]db.VerseFull)
		for _, f := range full {
			verses[f.VerseID] = f
		}
	}

	meta := map[string]any{
		"q":       q,
		"type":    mode,
		"total":   total,
		"limit":   limit,
		"offset":  offset,
		"took_ms": time.Since(start).Milliseconds(),
	}
	respondList(w, r, v3SearchPayload{Hits: hits, Verses: verses},
		PageMeta{Total: total, Limit: limit, Offset: offset},
		meta)
}

// respondTranslitHits writes the search payload for ?type=translit, where
// hits already carry verse_id (no word-level granularity in the FTS row).
// Same envelope as v3Search so clients see one consistent shape.
func (s *Server) respondTranslitHits(
	w http.ResponseWriter, r *http.Request,
	hits []db.Hit, total, limit, offset int, q, mode string,
	includeSpec includeSpec, textSpec textSpec,
	start time.Time,
) {
	verses := map[int]db.VerseFull{}
	if includeSpec.any() && len(hits) > 0 {
		uniq := make([]int, 0, len(hits))
		for _, h := range hits {
			uniq = append(uniq, h.VerseID)
		}
		metas, _, err := s.DB.ListVerseMetaByIDs(r.Context(), uniq)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		v, err, _ := s.flight.Do(flightKey(r), func() (any, error) {
			return s.resolveBatch(r.Context(), metas, includeSpec, textSpec)
		})
		if err != nil {
			s.internal(w, r, err)
			return
		}
		full := v.([]db.VerseFull)
		for _, f := range full {
			verses[f.VerseID] = f
		}
	}
	meta := map[string]any{
		"q":       q,
		"type":    mode,
		"total":   total,
		"limit":   limit,
		"offset":  offset,
		"took_ms": time.Since(start).Milliseconds(),
	}
	respondList(w, r, v3SearchPayload{Hits: hits, Verses: verses},
		PageMeta{Total: total, Limit: limit, Offset: offset},
		meta)
}

// ---------------------------------------------------------------------------
// v3 catalog handlers — return {by_id: {...}, list: [...]} for both lookup
// and iteration. Bandwidth is irrelevant (small, immutable, 30d CDN-cached);
// client ergonomics is not.
// ---------------------------------------------------------------------------

type catalogV3 struct {
	ByID map[string]any `json:"by_id"`
	List any            `json:"list"`
}

func (s *Server) v3CatalogTranslations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListTranslations(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	by := make(map[string]any, len(rows))
	for _, t := range rows {
		by[itoa(t.ID)] = t
	}
	respond(w, r, http.StatusOK, catalogV3{ByID: by, List: rows}, s.listMeta(map[string]any{"total": len(rows)}))
}

func (s *Server) v3CatalogTafsirs(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListTafsirs(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	by := make(map[string]any, len(rows))
	for _, t := range rows {
		by[itoa(t.ID)] = t
	}
	respond(w, r, http.StatusOK, catalogV3{ByID: by, List: rows}, s.listMeta(map[string]any{"total": len(rows)}))
}

func (s *Server) v3CatalogRecitations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListRecitations(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	by := make(map[string]any, len(rows))
	for _, t := range rows {
		by[itoa(t.ID)] = t
	}
	respond(w, r, http.StatusOK, catalogV3{ByID: by, List: rows}, s.listMeta(map[string]any{"total": len(rows)}))
}

func (s *Server) v3CatalogTransliterations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListTransliterationLangs(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	by := make(map[string]any, len(rows))
	for _, e := range rows {
		// Best-effort key extraction — language entries carry a "lang" or "code".
		if k, ok := e["lang"].(string); ok && k != "" {
			by[k] = e
		} else if k, ok := e["code"].(string); ok && k != "" {
			by[k] = e
		}
	}
	respond(w, r, http.StatusOK, catalogV3{ByID: by, List: rows}, s.listMeta(map[string]any{"total": len(rows)}))
}

func (s *Server) v3CatalogSurahInfoLangs(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListSurahInfoLangs(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	by := make(map[string]any, len(rows))
	for _, e := range rows {
		if k, ok := e["lang"].(string); ok && k != "" {
			by[k] = e
		}
	}
	respond(w, r, http.StatusOK, catalogV3{ByID: by, List: rows}, s.listMeta(map[string]any{"total": len(rows)}))
}

func boundaryFromMetas(field string, n int, metas []db.VerseMeta) (rangeBoundary, bool) {
	if len(metas) == 0 {
		return rangeBoundary{}, false
	}
	first := metas[0]
	last := metas[len(metas)-1]
	surahSet := make(map[int]struct{}, 8)
	surahs := make([]int, 0, 8)
	for _, m := range metas {
		if _, ok := surahSet[m.Surah]; !ok {
			surahSet[m.Surah] = struct{}{}
			surahs = append(surahs, m.Surah)
		}
	}
	return rangeBoundary{
		Field:         field,
		N:             n,
		FirstVerseKey: codes.VerseID(first.VerseID).Key(),
		LastVerseKey:  codes.VerseID(last.VerseID).Key(),
		VerseCount:    len(metas),
		SurahIDs:      surahs,
	}, true
}

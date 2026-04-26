// Package api wires HTTP routes to the db layer for /v2/*.
package api

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"golang.org/x/sync/singleflight"

	"github.com/vendelieu/quran-api/internal/cdn"
	"github.com/vendelieu/quran-api/internal/codes"
	"github.com/vendelieu/quran-api/internal/db"
	"github.com/vendelieu/quran-api/internal/encode"
)

// Server holds runtime dependencies.
type Server struct {
	DB     *db.Bundle
	Logger *slog.Logger
	CDN    cdn.Provider // optional; nil disables CDN-rewritten font URLs

	// flight deduplicates concurrent in-flight verse-batch resolutions for
	// the same canonical URL. After a CDN purge or fresh pod boot, dozens
	// of identical requests can arrive simultaneously; without this they
	// all do the same zstd decode + DB fan-out.
	flight singleflight.Group
}

// MountV2 attaches the /v2 routes onto r.
func (s *Server) MountV2(r chi.Router) {
	s.MountSpec(r)
	r.Get("/health", s.health)
	r.Get("/verses", s.getVerses)
	r.Get("/verse/random", s.getRandomVerse)
	r.Get("/verse/{key}", s.getVerse)
	r.Get("/verse/{key}/next", s.getNeighborVerse(+1))
	r.Get("/verse/{key}/prev", s.getNeighborVerse(-1))
	r.Get("/verse/{key}/words", s.getVerseWords)
	r.Get("/verse/{key}/morphology", s.getVerseMorphology)
	r.Get("/verse/{key}/translation/{tid}", s.getVerseTranslation)
	r.Get("/verse/{key}/tafsir/{tid}", s.getVerseTafsir)
	r.Get("/verse/{key}/audio/{rid}", s.getVerseAudio)
	r.Get("/verse/{key}/transliteration/{lang}", s.getVerseTransliteration)
	r.Get("/verse/{key}/themes", s.getVerseThemes)
	r.Get("/verse/{key}/similar", s.getVerseSimilar)
	r.Get("/verse/{key}/mutashabihat", s.getVerseMutashabihat)

	r.Get("/surahs", s.listSurahs)
	r.Get("/surah/{id}", s.getSurah)
	r.Get("/surah/{id}/verses", s.getSurahVerses)
	r.Get("/surah/{id}/info", s.getSurahInfo)

	r.Get("/range/{field}/{n}", s.getRange)

	r.Get("/search", s.search)

	r.Get("/word/{wid}", s.getWord)

	r.Get("/catalogs/translations", s.catalogTranslations)
	r.Get("/catalogs/tafsirs", s.catalogTafsirs)
	r.Get("/catalogs/recitations", s.catalogRecitations)
	r.Get("/catalogs/transliterations", s.catalogTransliterations)
	r.Get("/catalogs/surah-info-langs", s.catalogSurahInfoLangs)

	r.Get("/fonts", s.listFonts)
	r.Get("/fonts/{id}", s.getFont)
	r.Get("/fonts/{id}/{filename}", s.getFontFileURL)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func (s *Server) badRequest(w http.ResponseWriter, r *http.Request, code, msg string) {
	respondError(w, r, http.StatusBadRequest, code, msg, "")
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request, code, msg string) {
	respondError(w, r, http.StatusNotFound, code, msg, "")
}

func (s *Server) internal(w http.ResponseWriter, r *http.Request, err error) {
	s.Logger.Error("handler", "err", err, "path", r.URL.Path)
	respondError(w, r, http.StatusInternalServerError, "internal_error", "Internal server error", "")
}

func parseVerseParam(s string) (codes.VerseID, error) {
	return codes.ParseVerseKey(s)
}

func parseInt(s string, lo, hi int) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, err
	}
	if n < lo || n > hi {
		return 0, errors.New("out of range")
	}
	return n, nil
}

func parsePagination(r *http.Request, defLimit, maxLimit int) (limit, offset int) {
	limit = defLimit
	offset = 0
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= maxLimit {
			limit = n
		}
	}
	if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			offset = n
		}
	}
	return
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	var n int
	if err := s.DB.Core.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM verses").Scan(&n); err != nil {
		respondError(w, r, http.StatusServiceUnavailable, "db_unavailable", "Corpus not available", err.Error())
		return
	}
	respond(w, r, http.StatusOK, map[string]any{
		"status":         "ok",
		"verse_count":    n,
		"corpus_version": s.DB.CorpusVersion,
	}, nil)
}

func (s *Server) getVerse(w http.ResponseWriter, r *http.Request) {
	vid, err := parseVerseParam(chi.URLParam(r, "key"))
	if err != nil {
		s.badRequest(w, r, "invalid_key", "invalid verse key")
		return
	}
	full, ok, err := s.buildVerse(r, vid)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if !ok {
		s.notFound(w, r, "not_found", "verse not found")
		return
	}
	respond(w, r, http.StatusOK, full, nil)
}

// buildVerse fetches one verse plus its requested includes/text projection.
// Returns (zero, false, nil) when the verse does not exist — caller renders
// 404. Real DB errors propagate.
func (s *Server) buildVerse(r *http.Request, vid codes.VerseID) (db.VerseFull, bool, error) {
	meta, err := s.DB.GetVerseMeta(r.Context(), vid)
	if errors.Is(err, sql.ErrNoRows) {
		return db.VerseFull{}, false, nil
	}
	if err != nil {
		return db.VerseFull{}, false, err
	}
	ts := parseTextSpec(r)
	spec := parseIncludeSpec(r)
	out := db.VerseFull{VerseMeta: meta}
	if !ts.None {
		texts, err := s.DB.GetVerseTexts(r.Context(), vid)
		if err != nil {
			return db.VerseFull{}, false, err
		}
		out.Text = applyTextSpec(texts, ts)
	}
	if err := s.resolveSingle(r.Context(), vid, spec, ts, &out); err != nil {
		return db.VerseFull{}, false, err
	}
	applyFieldsSpec(&out, parseFieldsSpec(r))
	return out, true, nil
}

// getRandomVerse picks a uniformly random verse_id and either inlines the
// full verse (when `?inline=1` or includes are requested) or 302-redirects
// to the canonical /v2/verse/{key} URL. Redirect is preferable for caching:
// the random response itself is uncacheable, but the redirect target is.
func (s *Server) getRandomVerse(w http.ResponseWriter, r *http.Request) {
	vid, err := s.DB.RandomVerseID(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if r.URL.Query().Get("inline") == "1" || parseIncludeSpec(r).any() {
		full, ok, err := s.buildVerse(r, vid)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		if !ok {
			s.internal(w, r, errors.New("random verse vanished"))
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		respond(w, r, http.StatusOK, full, nil)
		return
	}
	target := "/v2/verse/" + vid.Key()
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	w.Header().Set("Location", target)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusFound)
}

// getNeighborVerse returns a handler that resolves to the next or previous
// verse in recitation order. step is +1 (next) or -1 (prev).
func (s *Server) getNeighborVerse(step int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		vid, err := parseVerseParam(chi.URLParam(r, "key"))
		if err != nil {
			s.badRequest(w, r, "invalid_key", "invalid verse key")
			return
		}
		var nb codes.VerseID
		if step > 0 {
			nb, err = s.DB.NextVerseID(r.Context(), vid)
		} else {
			nb, err = s.DB.PrevVerseID(r.Context(), vid)
		}
		if errors.Is(err, sql.ErrNoRows) {
			s.notFound(w, r, "no_neighbor", "no neighbor verse")
			return
		}
		if err != nil {
			s.internal(w, r, err)
			return
		}
		full, ok, err := s.buildVerse(r, nb)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		if !ok {
			s.internal(w, r, errors.New("neighbor verse vanished"))
			return
		}
		respond(w, r, http.StatusOK, full, nil)
	}
}

func (s *Server) getVerseWords(w http.ResponseWriter, r *http.Request) {
	vid, err := parseVerseParam(chi.URLParam(r, "key"))
	if err != nil {
		s.badRequest(w, r, "invalid_key", "invalid verse key")
		return
	}
	words, err := s.DB.ListWordsForVerse(r.Context(), vid)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if len(words) == 0 {
		s.notFound(w, r, "not_found", "verse not found")
		return
	}
	applyWordTextSpec(words, parseTextSpec(r))
	respond(w, r, http.StatusOK, words, map[string]any{"total": len(words)})
}

func (s *Server) getVerseMorphology(w http.ResponseWriter, r *http.Request) {
	vid, err := parseVerseParam(chi.URLParam(r, "key"))
	if err != nil {
		s.badRequest(w, r, "invalid_key", "invalid verse key")
		return
	}
	m, err := s.DB.ListMorphologyForVerse(r.Context(), vid)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, m, nil)
}

func (s *Server) getVerseTranslation(w http.ResponseWriter, r *http.Request) {
	vid, err := parseVerseParam(chi.URLParam(r, "key"))
	if err != nil {
		s.badRequest(w, r, "invalid_key", "invalid verse key")
		return
	}
	tid, err := parseInt(chi.URLParam(r, "tid"), 1, 9_999_999)
	if err != nil {
		s.badRequest(w, r, "invalid_param", "invalid translation id")
		return
	}
	entry, err := s.DB.GetTranslationEntry(r.Context(), tid, vid)
	if errors.Is(err, sql.ErrNoRows) {
		s.notFound(w, r, "not_found", "translation entry not found")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, entry, nil)
}

func (s *Server) getVerseTafsir(w http.ResponseWriter, r *http.Request) {
	vid, err := parseVerseParam(chi.URLParam(r, "key"))
	if err != nil {
		s.badRequest(w, r, "invalid_key", "invalid verse key")
		return
	}
	tid, err := parseInt(chi.URLParam(r, "tid"), 1, 9_999_999)
	if err != nil {
		s.badRequest(w, r, "invalid_param", "invalid tafsir id")
		return
	}
	entry, err := s.DB.GetTafsirEntry(r.Context(), tid, vid)
	if errors.Is(err, sql.ErrNoRows) {
		s.notFound(w, r, "not_found", "tafsir entry not found")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, entry, nil)
}

func (s *Server) getVerseAudio(w http.ResponseWriter, r *http.Request) {
	vid, err := parseVerseParam(chi.URLParam(r, "key"))
	if err != nil {
		s.badRequest(w, r, "invalid_key", "invalid verse key")
		return
	}
	rid, err := parseInt(chi.URLParam(r, "rid"), 1, 9_999_999)
	if err != nil {
		s.badRequest(w, r, "invalid_param", "invalid recitation id")
		return
	}
	a, err := s.DB.GetAyahAudio(r.Context(), rid, vid)
	if errors.Is(err, sql.ErrNoRows) {
		s.notFound(w, r, "not_found", "no audio for this verse + recitation")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, a, nil)
}

func (s *Server) getVerseTransliteration(w http.ResponseWriter, r *http.Request) {
	vid, err := parseVerseParam(chi.URLParam(r, "key"))
	if err != nil {
		s.badRequest(w, r, "invalid_key", "invalid verse key")
		return
	}
	lang := chi.URLParam(r, "lang")
	text, ok, err := s.DB.GetTransliteration(r.Context(), lang, vid)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if !ok {
		s.notFound(w, r, "not_found", "transliteration not found")
		return
	}
	respond(w, r, http.StatusOK, map[string]any{
		"verse_id": int(vid), "lang": lang, "text": text,
	}, nil)
}

func (s *Server) getVerseThemes(w http.ResponseWriter, r *http.Request) {
	vid, err := parseVerseParam(chi.URLParam(r, "key"))
	if err != nil {
		s.badRequest(w, r, "invalid_key", "invalid verse key")
		return
	}
	themes, err := s.DB.ListThemesForVerse(r.Context(), vid)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, map[string]any{
		"verse_id": int(vid), "themes": themes,
	}, nil)
}

func (s *Server) getVerseSimilar(w http.ResponseWriter, r *http.Request) {
	vid, err := parseVerseParam(chi.URLParam(r, "key"))
	if err != nil {
		s.badRequest(w, r, "invalid_key", "invalid verse key")
		return
	}
	pairs, err := s.DB.ListSimilarForVerse(r.Context(), vid)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, pairs, map[string]any{"total": len(pairs)})
}

func (s *Server) getVerseMutashabihat(w http.ResponseWriter, r *http.Request) {
	vid, err := parseVerseParam(chi.URLParam(r, "key"))
	if err != nil {
		s.badRequest(w, r, "invalid_key", "invalid verse key")
		return
	}
	pairs, err := s.DB.ListMutashabihatForVerse(r.Context(), vid)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, pairs, map[string]any{"total": len(pairs)})
}

func (s *Server) listSurahs(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListSurahs(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	for i := range rows {
		s.attachBismillah(&rows[i])
	}
	page := pageOf(r, rows, 500, 1000)
	respondList(w, r, page.Slice,
		PageMeta{Total: page.Total, Limit: page.Limit, Offset: page.Offset},
		s.listMeta(nil))
}

func (s *Server) getSurah(w http.ResponseWriter, r *http.Request) {
	id, err := parseInt(chi.URLParam(r, "id"), 1, 114)
	if err != nil {
		s.badRequest(w, r, "invalid_param", "surah must be 1-114")
		return
	}
	row, err := s.DB.GetSurah(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		s.notFound(w, r, "not_found", "surah not found")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.attachBismillah(&row)
	respond(w, r, http.StatusOK, row, nil)
}

// attachBismillah populates row.Bismillah when the surah is conventionally
// preceded by the basmala. Surah 1 (Al-Fatihah) IS the basmala (verse 1) so
// we don't double-render it on the surah header.
func (s *Server) attachBismillah(row *db.Surah) {
	if row.BismillahPre && row.ID != 1 {
		row.Bismillah = s.DB.Bismillah
	}
}

// listMeta merges corpus_version into a list endpoint's meta block. Lets
// clients invalidate caches deterministically when the corpus changes.
func (s *Server) listMeta(m map[string]any) map[string]any {
	if m == nil {
		m = make(map[string]any, 1)
	}
	if s.DB.CorpusVersion != "" {
		m["corpus_version"] = s.DB.CorpusVersion
	}
	return m
}

// pagedSlice carries paginated output + meta numbers.
type pagedSlice[T any] struct {
	Slice                []T
	Total, Limit, Offset int
}

// pageOf parses pagination from r and slices xs accordingly.
func pageOf[T any](r *http.Request, xs []T, defLimit, maxLimit int) pagedSlice[T] {
	limit, offset := parsePagination(r, defLimit, maxLimit)
	total := len(xs)
	if offset >= total {
		return pagedSlice[T]{Slice: nil, Total: total, Limit: limit, Offset: offset}
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return pagedSlice[T]{Slice: xs[offset:end], Total: total, Limit: limit, Offset: offset}
}

func (s *Server) getSurahVerses(w http.ResponseWriter, r *http.Request) {
	id, err := parseInt(chi.URLParam(r, "id"), 1, 114)
	if err != nil {
		s.badRequest(w, r, "invalid_param", "surah must be 1-114")
		return
	}
	verses, err := s.DB.ListVersesByRange(r.Context(), "surah", id)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	total := len(verses)
	limit, offset := parsePagination(r, 286, 286)
	if offset >= total {
		verses = nil
	} else {
		end := offset + limit
		if end > total {
			end = total
		}
		verses = verses[offset:end]
	}

	page := PageMeta{Total: total, Limit: limit, Offset: offset}

	// Wave 3.4: stream long verse lists chunk-by-chunk (32 verses per
	// chunk). Drops TTFB on Al-Baqarah-with-tafsir from ~150 ms to ~15 ms;
	// peak server memory drops ~10×. Short lists (<32 verses) return in
	// one shot via the same code path — the chunk loop just runs once.
	if len(verses) > 0 && encode.Negotiate(r) == encode.FormatJSON {
		streamVerses(w, r, verses, page, nil, 32, func(chunk []db.VerseMeta) ([]db.VerseFull, error) {
			return s.batchVerses(r, chunk)
		})
		return
	}

	full, err := s.batchVerses(r, verses)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respondList(w, r, full, page, nil)
}

func (s *Server) getSurahInfo(w http.ResponseWriter, r *http.Request) {
	id, err := parseInt(chi.URLParam(r, "id"), 1, 114)
	if err != nil {
		s.badRequest(w, r, "invalid_param", "surah must be 1-114")
		return
	}
	lang := r.URL.Query().Get("lang")
	if lang == "" {
		lang = "english"
	}
	info, ok, err := s.DB.GetSurahInfo(r.Context(), lang, id)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if !ok {
		s.notFound(w, r, "not_found", "no surah info for that lang")
		return
	}
	respond(w, r, http.StatusOK, info, nil)
}

func (s *Server) getRange(w http.ResponseWriter, r *http.Request) {
	field := chi.URLParam(r, "field")
	switch field {
	case "page", "juz", "hizb", "ruku", "manzil", "surah":
	default:
		s.badRequest(w, r, "invalid_param", "field must be one of page,juz,hizb,ruku,manzil,surah")
		return
	}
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
	full, err := s.batchVerses(r, rows)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, full, map[string]any{
		"total": len(rows), "field": field, "n": n,
	})
}

// maxBatchVerses caps the number of verses we will hydrate with includes per
// request — guards against e.g. /v2/range/juz/30 with all five tafsirs
// fanning out to thousands of zstd decodes.
const maxBatchVerses = 600

// batchVerses turns []db.VerseMeta into []db.VerseFull, applying the request's
// ?include=, ?text=, and ?fields= projections. Deduplicated via singleflight
// on the canonical URL: identical concurrent requests perform the work once.
func (s *Server) batchVerses(r *http.Request, metas []db.VerseMeta) ([]db.VerseFull, error) {
	if len(metas) > maxBatchVerses {
		metas = metas[:maxBatchVerses]
	}
	v, err, _ := s.flight.Do(flightKey(r), func() (any, error) {
		return s.resolveBatch(r.Context(), metas, parseIncludeSpec(r), parseTextSpec(r))
	})
	if err != nil {
		return nil, err
	}
	full := v.([]db.VerseFull)
	if spec := parseFieldsSpec(r); spec != nil {
		// Note: full was returned by singleflight and may be shared with
		// other concurrent waiters. Copy before projecting so we don't
		// mutate someone else's view.
		out := make([]db.VerseFull, len(full))
		copy(out, full)
		for i := range out {
			applyFieldsSpec(&out[i], spec)
		}
		full = out
	}
	return full, nil
}

// flightKey produces a deterministic singleflight key from the request URL.
// Same canonicalisation as the ETag middleware: path + sorted query.
// Format negotiation does not matter for the underlying data shape.
func flightKey(r *http.Request) string {
	q := r.URL.Query()
	if len(q) == 0 {
		return r.URL.Path
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.Grow(len(r.URL.Path) + 64)
	b.WriteString(r.URL.Path)
	b.WriteByte('?')
	for i, k := range keys {
		for j, v := range q[k] {
			if i+j > 0 {
				b.WriteByte('&')
			}
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(v)
		}
	}
	return b.String()
}

// getVerses bulk-fetches verses by id list. Capped at 100 per call so that a
// fan-out of e.g. ?include=tafsir:23 stays bounded.
func (s *Server) getVerses(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("ids"))
	if raw == "" {
		s.badRequest(w, r, "invalid_param", "ids is required (comma-separated verse keys or ids)")
		return
	}
	parts := strings.Split(raw, ",")
	if len(parts) > 100 {
		s.badRequest(w, r, "invalid_param", "max 100 ids per call")
		return
	}
	vids := make([]int, 0, len(parts))
	seen := make(map[int]struct{}, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		vid, err := codes.ParseVerseKey(p)
		if err != nil {
			s.badRequest(w, r, "invalid_param", "invalid verse id: "+p)
			return
		}
		if _, dup := seen[int(vid)]; dup {
			continue
		}
		seen[int(vid)] = struct{}{}
		vids = append(vids, int(vid))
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
	meta := map[string]any{"total": len(full), "requested": len(vids)}
	if len(missingKeys) > 0 {
		meta["missing"] = missingKeys
	}
	respond(w, r, http.StatusOK, full, meta)
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		s.badRequest(w, r, "invalid_param", "q is required")
		return
	}
	mode := r.URL.Query().Get("type")
	if mode == "" {
		mode = "fts"
	}

	// When ?include= is used we cap limit to bound fan-out (each include
	// triggers one extra batched query against the result-verse set).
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
	default:
		s.badRequest(w, r, "invalid_param", "type must be one of: fts, root, lemma, exact")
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

	meta := map[string]any{
		"q":      q,
		"type":   mode,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	}

	// When include is requested, fan out and embed full verse rows alongside
	// the hits. A single verse only appears once even if multiple hits land
	// in it.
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
		// Encode `verses` as a map vid->full so consumers can look up by id
		// without a second pass. Keys are stringified ints (JSON requires).
		versesByID := make(map[int]db.VerseFull, len(full))
		for _, f := range full {
			versesByID[f.VerseID] = f
		}
		respond(w, r, http.StatusOK, map[string]any{
			"hits":   hits,
			"verses": versesByID,
		}, meta)
		return
	}

	respond(w, r, http.StatusOK, hits, meta)
}

func (s *Server) getWord(w http.ResponseWriter, r *http.Request) {
	wid, err := parseInt(chi.URLParam(r, "wid"), 1, 9_999_999)
	if err != nil {
		s.badRequest(w, r, "invalid_param", "invalid word id")
		return
	}
	word, err := s.DB.GetWordByID(r.Context(), wid)
	if errors.Is(err, sql.ErrNoRows) {
		s.notFound(w, r, "not_found", "word not found")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, word, nil)
}

func (s *Server) catalogTranslations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListTranslations(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	page := pageOf(r, rows, 500, 1000)
	respondList(w, r, page.Slice,
		PageMeta{Total: page.Total, Limit: page.Limit, Offset: page.Offset},
		s.listMeta(nil))
}

func (s *Server) catalogTafsirs(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListTafsirs(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	page := pageOf(r, rows, 500, 1000)
	respondList(w, r, page.Slice,
		PageMeta{Total: page.Total, Limit: page.Limit, Offset: page.Offset},
		s.listMeta(nil))
}

func (s *Server) catalogRecitations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListRecitations(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	page := pageOf(r, rows, 500, 1000)
	respondList(w, r, page.Slice,
		PageMeta{Total: page.Total, Limit: page.Limit, Offset: page.Offset},
		s.listMeta(nil))
}

func (s *Server) catalogTransliterations(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListTransliterationLangs(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, rows, s.listMeta(map[string]any{"total": len(rows)}))
}

func (s *Server) catalogSurahInfoLangs(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListSurahInfoLangs(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, rows, s.listMeta(map[string]any{"total": len(rows)}))
}

// ---------------------------------------------------------------------------
// Fonts (catalog + CDN-rewritten URLs)
// ---------------------------------------------------------------------------

// fontEntryWithURLs is the wire shape: per-file CDN URLs instead of bytes.
type fontEntryWithURLs struct {
	ID        string            `json:"id"`
	DetailURL *string           `json:"detail_url,omitempty"`
	FileCount int               `json:"file_count"`
	Files     map[string]string `json:"files"` // filename → CDN URL
}

func (s *Server) buildFontEntry(e db.FontCatalogEntry) fontEntryWithURLs {
	out := fontEntryWithURLs{ID: e.ID, DetailURL: e.DetailURL, FileCount: len(e.Files)}
	if s.CDN != nil && len(e.Files) > 0 {
		out.Files = make(map[string]string, len(e.Files))
		for _, f := range e.Files {
			out.Files[f] = s.CDN.FontURL(e.ID, f)
		}
	}
	return out
}

func (s *Server) listFonts(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.ListFonts(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, e := range rows {
		out = append(out, map[string]any{
			"id":         e.ID,
			"detail_url": e.DetailURL,
			"file_count": len(e.Files),
		})
	}
	respond(w, r, http.StatusOK, out, map[string]any{
		"total": len(out), "cdn_enabled": s.CDN != nil,
	})
}

func (s *Server) getFont(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !isAllDigits(id) {
		s.badRequest(w, r, "invalid_param", "font id must be numeric")
		return
	}
	row, err := s.DB.GetFont(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		s.notFound(w, r, "not_found", "font not found")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	respond(w, r, http.StatusOK, s.buildFontEntry(row), nil)
}

// getFontFileURL is a 302 redirect to the CDN URL for one specific file.
// Falls back to 503 when no CDN is configured.
func (s *Server) getFontFileURL(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	filename := chi.URLParam(r, "filename")
	if !isAllDigits(id) {
		s.badRequest(w, r, "invalid_param", "font id must be numeric")
		return
	}
	if !isSafeFontFilename(filename) {
		s.badRequest(w, r, "invalid_param", "invalid filename")
		return
	}
	if s.CDN == nil {
		respondError(w, r, http.StatusServiceUnavailable,
			"cdn_not_configured", "font CDN is not configured",
			"set CDN_OWNER and CDN_REPO env vars")
		return
	}
	u := s.CDN.FontURL(id, filename)
	w.Header().Set("Location", u)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.WriteHeader(http.StatusFound)
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isSafeFontFilename(s string) bool {
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") || strings.HasPrefix(s, "/") {
		return false
	}
	for _, c := range s {
		if c == 0 || c == '\\' {
			return false
		}
	}
	return true
}

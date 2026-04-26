package db

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/vendelieu/quran-api/internal/codes"
)

// VerseMeta mirrors the verses table.
//
// `VerseKey` is a derived "S:A" string set by scanVerseMeta — convenient for
// API consumers who do not want to reconstruct it from `surah`+`ayah`.
type VerseMeta struct {
	VerseID    int          `json:"verse_id"`
	VerseKey   string       `json:"verse_key"`
	Surah      int          `json:"surah"`
	Ayah       int          `json:"ayah"`
	Page       int          `json:"page"`
	Juz        int          `json:"juz"`
	Hizb       int          `json:"hizb"`
	RubElHizb  *int         `json:"rub_el_hizb,omitempty"`
	Ruku       int          `json:"ruku"`
	Manzil     int          `json:"manzil"`
	WordsCount int          `json:"words_count"`
	Sajdah     codes.Sajdah `json:"-"`
}

// VerseTexts is the per-script text for a verse.
type VerseTexts struct {
	Uthmani  *string `json:"uthmani,omitempty"`
	Simple   *string `json:"simple,omitempty"`
	Indopak  *string `json:"indopak,omitempty"`
	Tajweed  *string `json:"tajweed,omitempty"`
	QpcHafs  *string `json:"qpc_hafs,omitempty"`
}

// Word is a single word row joined with all script columns.
type Word struct {
	WordID    int     `json:"word_id"`
	VerseID   int     `json:"verse_id"`
	Position  int     `json:"position"`
	Page      *int    `json:"page,omitempty"`
	Line      *int    `json:"line,omitempty"`
	Uthmani   *string `json:"uthmani,omitempty"`
	Indopak   *string `json:"indopak,omitempty"`
	Simple    *string `json:"simple,omitempty"`
	Tajweed   *string `json:"tajweed,omitempty"`
	QpcHafs   *string `json:"qpc_hafs,omitempty"`
	CodeV1    *string `json:"code_v1,omitempty"`
	CodeV2    *string `json:"code_v2,omitempty"`
	PauseMark *string `json:"pause_mark,omitempty"`
}

// MorphSegment is a sub-word morphology row.
type MorphSegment struct {
	WordID        int     `json:"-"`
	SegIndex      int     `json:"seg_index"`
	Form          *string `json:"form,omitempty"`
	POS           *string `json:"pos,omitempty"`
	SegmentType   *string `json:"segment_type,omitempty"`
	Root          *string `json:"root,omitempty"`
	Lemma         *string `json:"lemma,omitempty"`
	Gender        *string `json:"gender,omitempty"`
	Number        *string `json:"number,omitempty"`
	Case          *string `json:"case,omitempty"`
	State         *string `json:"state,omitempty"`
	Aspect        *string `json:"aspect,omitempty"`
	Voice         *string `json:"voice,omitempty"`
	Mood          *string `json:"mood,omitempty"`
	Person        *string `json:"person,omitempty"`
	VerbForm      *string `json:"verb_form,omitempty"`
	SyntaxRole    *string `json:"syntax_role,omitempty"`
	Declinability *string `json:"declinability,omitempty"`
	CaseMood      *string `json:"case_mood,omitempty"`
	Gloss         *string `json:"gloss,omitempty"`
}

// Surah holds catalog rows.
type Surah struct {
	ID              int     `json:"id"`
	NameArabic      string  `json:"name_arabic"`
	NameSimple      string  `json:"name_simple"`
	NameComplex     *string `json:"name_complex,omitempty"`
	RevelationPlace *string `json:"revelation_place,omitempty"`
	RevelationOrder *int    `json:"revelation_order,omitempty"`
	VersesCount     int     `json:"verses_count"`
	BismillahPre    bool    `json:"bismillah_pre"`
	FirstPage       *int    `json:"first_page,omitempty"`
	LastPage        *int    `json:"last_page,omitempty"`
	// Bismillah is the QPC-Hafs script bismillah text. Populated by the
	// API layer (it lives on the Bundle, not in the surahs table).
	Bismillah string `json:"bismillah,omitempty"`
}

// VerseFull bundles meta + texts + (optionally) every includable sibling
// resource for one verse. All include fields use `omitempty` so callers who
// did not request them never see empty containers.
type VerseFull struct {
	VerseMeta
	Text             *VerseTexts              `json:"text,omitempty"`
	Words            []Word                   `json:"words,omitempty"`
	Morphology       map[int][]MorphSegment   `json:"morphology,omitempty"` // keyed by position
	Translations     map[int]TranslationEntry `json:"translations,omitempty"`
	Tafsirs          map[int]TafsirEntry      `json:"tafsirs,omitempty"`
	Audios           map[int]AyahAudio        `json:"audios,omitempty"`
	Transliterations map[string]string        `json:"transliterations,omitempty"`
	Themes           []string                 `json:"themes,omitempty"`
	Similar          []SimilarPair            `json:"similar,omitempty"`
	Mutashabihat     []MutashabihatPair       `json:"mutashabihat,omitempty"`
}

// Translation entry returned to clients.
type Translation struct {
	ID        int             `json:"id"`
	Name      *string         `json:"name,omitempty"`
	Language  *string         `json:"language,omitempty"`
	Author    *string         `json:"author,omitempty"`
	Direction *string         `json:"direction,omitempty"`
}

type TranslationEntry struct {
	Text      string          `json:"text"`
	Footnotes []json.RawMessage `json:"footnotes,omitempty"`
}

// Tafsir catalog entry.
type Tafsir struct {
	ID       int     `json:"id"`
	Name     *string `json:"name,omitempty"`
	Language *string `json:"language,omitempty"`
	Author   *string `json:"author,omitempty"`
	Type     *string `json:"type,omitempty"`
}

type TafsirEntry struct {
	VerseID   int     `json:"verse_id"`
	HTML      string  `json:"text"`
	GroupFrom *int    `json:"group_from,omitempty"`
	GroupTo   *int    `json:"group_to,omitempty"`
}

// Recitation catalog entry.
type Recitation struct {
	ID            int     `json:"id"`
	Reciter       *string `json:"reciter,omitempty"`
	Name          *string `json:"name,omitempty"`
	Style         *string `json:"style,omitempty"`
	AudioFormat   *string `json:"audio_format,omitempty"`
	URLTemplate   *string `json:"url_template,omitempty"`
	SegmentsCount int     `json:"segments_count"`
	FilesCount    *int    `json:"files_count,omitempty"`
	RelativePath  *string `json:"relative_path,omitempty"`
}

// AudioSegment is one (word_index, start_ms, end_ms) tuple.
type AudioSegment struct {
	Word    int `json:"word"`
	StartMs int `json:"start_ms"`
	EndMs   int `json:"end_ms"`
}

// AyahAudio is per-verse playback info.
type AyahAudio struct {
	VerseID    int            `json:"verse_id"`
	URL        string         `json:"url"`
	DurationMs *int           `json:"duration_ms,omitempty"`
	Segments   []AudioSegment `json:"segments,omitempty"`
}

// ---------------------------------------------------------------------------
// Verse
// ---------------------------------------------------------------------------

const verseMetaCols = "verse_id, surah, ayah, page, juz, hizb, rub_el_hizb, ruku, manzil, words_count, sajdah"

func scanVerseMeta(scan func(...any) error) (VerseMeta, error) {
	var v VerseMeta
	var rub, sajdah sql.NullInt64
	err := scan(&v.VerseID, &v.Surah, &v.Ayah, &v.Page, &v.Juz, &v.Hizb, &rub, &v.Ruku, &v.Manzil, &v.WordsCount, &sajdah)
	if err != nil {
		return v, err
	}
	if rub.Valid {
		i := int(rub.Int64)
		v.RubElHizb = &i
	}
	if sajdah.Valid {
		v.Sajdah = codes.Sajdah(sajdah.Int64)
	}
	v.VerseKey = codes.VerseID(v.VerseID).Key()
	return v, nil
}

// GetVerseMeta returns one row from `verses` or sql.ErrNoRows.
func (b *Bundle) GetVerseMeta(ctx context.Context, vid codes.VerseID) (VerseMeta, error) {
	if b.caches != nil && b.caches.VerseMeta != nil {
		return b.caches.VerseMeta.GetOrFetch(vid, func() (VerseMeta, error) {
			return b.fetchVerseMeta(ctx, vid)
		})
	}
	return b.fetchVerseMeta(ctx, vid)
}

func (b *Bundle) fetchVerseMeta(ctx context.Context, vid codes.VerseID) (VerseMeta, error) {
	row := b.Core.QueryRowContext(ctx, "SELECT "+verseMetaCols+" FROM verses WHERE verse_id = ?", int(vid))
	return scanVerseMeta(row.Scan)
}

// GetVerseTexts returns all per-script text columns for one verse.
func (b *Bundle) GetVerseTexts(ctx context.Context, vid codes.VerseID) (VerseTexts, error) {
	if b.caches != nil && b.caches.VerseTexts != nil {
		return b.caches.VerseTexts.GetOrFetch(vid, func() (VerseTexts, error) {
			return b.fetchVerseTexts(ctx, vid)
		})
	}
	return b.fetchVerseTexts(ctx, vid)
}

func (b *Bundle) fetchVerseTexts(ctx context.Context, vid codes.VerseID) (VerseTexts, error) {
	var t VerseTexts
	row := b.Core.QueryRowContext(ctx,
		"SELECT uthmani, simple, indopak, tajweed, qpc_hafs FROM verse_text WHERE verse_id = ?", int(vid))
	err := row.Scan(&t.Uthmani, &t.Simple, &t.Indopak, &t.Tajweed, &t.QpcHafs)
	if errors.Is(err, sql.ErrNoRows) {
		return t, nil
	}
	return t, err
}

// RandomVerseID returns one verse_id at random. Uses SQLite RANDOM(), which
// is fine on a 6,236-row table (a single full scan + sort is microseconds).
func (b *Bundle) RandomVerseID(ctx context.Context) (codes.VerseID, error) {
	var v int
	err := b.Core.QueryRowContext(ctx,
		"SELECT verse_id FROM verses ORDER BY RANDOM() LIMIT 1").Scan(&v)
	return codes.VerseID(v), err
}

// NextVerseID returns the next verse_id in recitation order, or sql.ErrNoRows
// when called on the last verse (114:6).
func (b *Bundle) NextVerseID(ctx context.Context, vid codes.VerseID) (codes.VerseID, error) {
	var v int
	err := b.Core.QueryRowContext(ctx,
		"SELECT verse_id FROM verses WHERE verse_id > ? ORDER BY verse_id LIMIT 1",
		int(vid)).Scan(&v)
	return codes.VerseID(v), err
}

// PrevVerseID returns the previous verse_id in recitation order, or
// sql.ErrNoRows on the first verse (1:1).
func (b *Bundle) PrevVerseID(ctx context.Context, vid codes.VerseID) (codes.VerseID, error) {
	var v int
	err := b.Core.QueryRowContext(ctx,
		"SELECT verse_id FROM verses WHERE verse_id < ? ORDER BY verse_id DESC LIMIT 1",
		int(vid)).Scan(&v)
	return codes.VerseID(v), err
}

// ListVersesByRange returns meta rows whose `field` (page, juz, hizb, ruku,
// manzil, surah) equals `n`, ordered by verse_id.
func (b *Bundle) ListVersesByRange(ctx context.Context, field string, n int) ([]VerseMeta, error) {
	switch field {
	case "page", "juz", "hizb", "ruku", "manzil", "surah":
	default:
		return nil, fmt.Errorf("invalid range field: %s", field)
	}
	if b.caches != nil && b.caches.Range != nil {
		return b.caches.Range.GetOrFetch(field+":"+strconv.Itoa(n), func() ([]VerseMeta, error) {
			return b.fetchVersesByRange(ctx, field, n)
		})
	}
	return b.fetchVersesByRange(ctx, field, n)
}

func (b *Bundle) fetchVersesByRange(ctx context.Context, field string, n int) ([]VerseMeta, error) {
	rows, err := b.Core.QueryContext(ctx,
		"SELECT "+verseMetaCols+" FROM verses WHERE "+field+" = ? ORDER BY verse_id", n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]VerseMeta, 0, 32)
	for rows.Next() {
		v, err := scanVerseMeta(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Words + morphology
// ---------------------------------------------------------------------------

func (b *Bundle) ListWordsForVerse(ctx context.Context, vid codes.VerseID) ([]Word, error) {
	rows, err := b.Core.QueryContext(ctx,
		"SELECT word_id, verse_id, position, page, line, uthmani, indopak, simple, tajweed, qpc_hafs, code_v1, code_v2, pause_mark "+
			"FROM words WHERE verse_id = ? ORDER BY position", int(vid))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Word, 0, 16)
	for rows.Next() {
		var w Word
		if err := rows.Scan(&w.WordID, &w.VerseID, &w.Position, &w.Page, &w.Line,
			&w.Uthmani, &w.Indopak, &w.Simple, &w.Tajweed, &w.QpcHafs,
			&w.CodeV1, &w.CodeV2, &w.PauseMark); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// ListWordsForPage returns every word on mushaf page n, ordered by line then
// position. Implementation note: rather than scanning the 6.2M-row words
// table directly (no index on page in pre-3.7 corpora), we first ask the
// `verses` table (indexed on page) which verses cross this page, then walk
// their words and filter to page=n. This bounds the scan to ~50 verses ×
// ~10 words per page.
//
// A future build can drop a `(page, line, position)` index on words and
// switch to a single-table query; the API surface is unchanged.
func (b *Bundle) ListWordsForPage(ctx context.Context, page int) ([]Word, error) {
	verses, err := b.ListVersesByRange(ctx, "page", page)
	if err != nil {
		return nil, err
	}
	if len(verses) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(verses)+1)
	for _, v := range verses {
		args = append(args, v.VerseID)
	}
	args = append(args, page)
	q := "SELECT word_id, verse_id, position, page, line, uthmani, indopak, simple, tajweed, qpc_hafs, code_v1, code_v2, pause_mark " +
		"FROM words WHERE verse_id IN (" + placeholders(len(verses)) + ") AND page = ? " +
		"ORDER BY line, verse_id, position"
	rows, err := b.Core.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Word, 0, 64)
	for rows.Next() {
		var w Word
		if err := rows.Scan(&w.WordID, &w.VerseID, &w.Position, &w.Page, &w.Line,
			&w.Uthmani, &w.Indopak, &w.Simple, &w.Tajweed, &w.QpcHafs,
			&w.CodeV1, &w.CodeV2, &w.PauseMark); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (b *Bundle) ListMorphologyForVerse(ctx context.Context, vid codes.VerseID) (map[int][]MorphSegment, error) {
	rows, err := b.Core.QueryContext(ctx, `
		SELECT w.position, s.word_id, s.seg_index, s.form, s.pos, s.segment_type, s.root, s.lemma,
		       s.gender, s."number", s."case", s.state, s.aspect, s.voice, s.mood,
		       s.person, s.verb_form, s.syntax_role, s.declinability, s.case_mood, s.gloss
		FROM word_segments s
		JOIN words w ON w.word_id = s.word_id
		WHERE w.verse_id = ?
		ORDER BY w.position, s.seg_index`, int(vid))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int][]MorphSegment)
	for rows.Next() {
		var pos int
		var s MorphSegment
		if err := rows.Scan(&pos, &s.WordID, &s.SegIndex, &s.Form, &s.POS, &s.SegmentType, &s.Root, &s.Lemma,
			&s.Gender, &s.Number, &s.Case, &s.State, &s.Aspect, &s.Voice, &s.Mood,
			&s.Person, &s.VerbForm, &s.SyntaxRole, &s.Declinability, &s.CaseMood, &s.Gloss); err != nil {
			return nil, err
		}
		out[pos] = append(out[pos], s)
	}
	return out, rows.Err()
}

// SearchByRoot returns word_ids whose morphology has the exact root.
//
// Roots are stored verbatim in the morphology table (with diacritics) — but
// users almost always type them without harakat. We do NOT normalise here:
// roots in source data are already bare letters (e.g. "أله", "رحم"). If
// future imports change that we'd revisit.
func (b *Bundle) SearchByRoot(ctx context.Context, root string, limit, offset int) ([]int, int, error) {
	var total int
	if err := b.Core.QueryRowContext(ctx,
		"SELECT COUNT(DISTINCT word_id) FROM word_segments WHERE root = ?", root).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := b.Core.QueryContext(ctx,
		"SELECT DISTINCT word_id FROM word_segments WHERE root = ? ORDER BY word_id LIMIT ? OFFSET ?",
		root, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]int, 0, limit)
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, 0, err
		}
		out = append(out, n)
	}
	return out, total, rows.Err()
}

func (b *Bundle) SearchByLemma(ctx context.Context, lemma string, limit, offset int) ([]int, int, error) {
	var total int
	if err := b.Core.QueryRowContext(ctx,
		"SELECT COUNT(DISTINCT word_id) FROM word_segments WHERE lemma = ?", lemma).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := b.Core.QueryContext(ctx,
		"SELECT DISTINCT word_id FROM word_segments WHERE lemma = ? ORDER BY word_id LIMIT ? OFFSET ?",
		lemma, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]int, 0, limit)
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, 0, err
		}
		out = append(out, n)
	}
	return out, total, rows.Err()
}

func (b *Bundle) SearchByExactArabicWord(ctx context.Context, word string, limit, offset int) ([]int, int, error) {
	var total int
	if err := b.Core.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM words WHERE uthmani = ? OR simple = ?", word, word).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := b.Core.QueryContext(ctx,
		"SELECT word_id FROM words WHERE uthmani = ? OR simple = ? ORDER BY word_id LIMIT ? OFFSET ?",
		word, word, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]int, 0, limit)
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, 0, err
		}
		out = append(out, n)
	}
	return out, total, rows.Err()
}

// SearchFTS runs a unicode61 FTS5 query (ranked) and returns the matching
// word_ids in score order.
func (b *Bundle) SearchFTS(ctx context.Context, q string, limit, offset int) ([]int, int, error) {
	// Sanitize query: FTS5 needs quoted tokens for non-ASCII safety. The
	// simplest robust approach is to wrap each whitespace-separated term in
	// double quotes, escaping internal quotes. We also strip Arabic combining
	// marks and decompose presentation forms — see normalizeQuery — so that
	// query tokens match what the build-time indexer wrote into uthmani_search.
	q = NormalizeQuery(q)
	terms := strings.Fields(q)
	if len(terms) == 0 {
		return nil, 0, nil
	}
	safe := make([]string, len(terms))
	for i, t := range terms {
		safe[i] = `"` + strings.ReplaceAll(t, `"`, `""`) + `"`
	}
	matchExpr := strings.Join(safe, " ")

	var total int
	if err := b.Core.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM words_fts WHERE words_fts MATCH ?", matchExpr).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := b.Core.QueryContext(ctx,
		"SELECT rowid FROM words_fts WHERE words_fts MATCH ? ORDER BY rank LIMIT ? OFFSET ?",
		matchExpr, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]int, 0, limit)
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, 0, err
		}
		out = append(out, n)
	}
	return out, total, rows.Err()
}

// SearchByGloss runs an English-side FTS over the gloss_fts table built in
// Wave 3.2. Porter stemming + diacritic folding: a query for "mercy" matches
// "merciful", "mercifully", and the Arabic-script columns are not consulted.
//
// Returns word_ids (translated to verse_ids by LookupHits), the total
// count, or sql.ErrNoRows-friendly empty results when the gloss_fts table
// is missing (pre-3.2 corpora — degrades gracefully).
func (b *Bundle) SearchByGloss(ctx context.Context, q string, limit, offset int) ([]int, int, error) {
	q = strings.TrimSpace(q)
	terms := strings.Fields(q)
	if len(terms) == 0 {
		return nil, 0, nil
	}
	safe := make([]string, len(terms))
	for i, t := range terms {
		safe[i] = `"` + strings.ReplaceAll(t, `"`, `""`) + `"`
	}
	matchExpr := strings.Join(safe, " ")

	var total int
	err := b.Core.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM gloss_fts WHERE gloss_fts MATCH ?", matchExpr).Scan(&total)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, 0, nil // pre-3.2 corpus
		}
		return nil, 0, err
	}
	rows, err := b.Core.QueryContext(ctx,
		"SELECT word_id FROM gloss_fts WHERE gloss_fts MATCH ? ORDER BY rank LIMIT ? OFFSET ?",
		matchExpr, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]int, 0, limit)
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, 0, err
		}
		out = append(out, n)
	}
	return out, total, rows.Err()
}

// SearchByTranslit runs FTS over translit_fts (resources.db). Returns
// verse_ids directly — no need to resolve through LookupHits since the
// rowid is the verse_id. Caller can use ListVerseMetaByIDs.
//
// Note: returns ([]int, int, error) where the []int is verse_ids (not
// word_ids). Callers that hit this from /search must be aware: the search
// handler bridges by emitting a "verse_id" → "word_id" mapping that's a
// nil position for translit hits (no word granularity).
func (b *Bundle) SearchByTranslit(ctx context.Context, q string, limit, offset int) ([]int, int, error) {
	q = strings.TrimSpace(q)
	terms := strings.Fields(q)
	if len(terms) == 0 {
		return nil, 0, nil
	}
	safe := make([]string, len(terms))
	for i, t := range terms {
		safe[i] = `"` + strings.ReplaceAll(t, `"`, `""`) + `"`
	}
	matchExpr := strings.Join(safe, " ")

	var total int
	err := b.Resources.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM translit_fts WHERE translit_fts MATCH ?", matchExpr).Scan(&total)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	rows, err := b.Resources.QueryContext(ctx,
		"SELECT verse_id FROM translit_fts WHERE translit_fts MATCH ? ORDER BY rank LIMIT ? OFFSET ?",
		matchExpr, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]int, 0, limit)
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, 0, err
		}
		out = append(out, n)
	}
	return out, total, rows.Err()
}

// ListWordsForVerses returns all words for a list of verse ids, grouped by
// verse_id, in position order. Used by batched include resolution.
func (b *Bundle) ListWordsForVerses(ctx context.Context, vids []int) (map[int][]Word, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(vids))
	for _, v := range vids {
		args = append(args, v)
	}
	rows, err := b.Core.QueryContext(ctx,
		"SELECT word_id, verse_id, position, page, line, uthmani, indopak, simple, tajweed, qpc_hafs, code_v1, code_v2, pause_mark "+
			"FROM words WHERE verse_id IN ("+placeholders(len(vids))+") ORDER BY verse_id, position", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int][]Word, len(vids))
	for rows.Next() {
		var w Word
		if err := rows.Scan(&w.WordID, &w.VerseID, &w.Position, &w.Page, &w.Line,
			&w.Uthmani, &w.Indopak, &w.Simple, &w.Tajweed, &w.QpcHafs,
			&w.CodeV1, &w.CodeV2, &w.PauseMark); err != nil {
			return nil, err
		}
		out[w.VerseID] = append(out[w.VerseID], w)
	}
	return out, rows.Err()
}

// ListMorphologyForVerses returns morphology segments for a list of verses,
// grouped by verse_id and then keyed by word position within each verse.
func (b *Bundle) ListMorphologyForVerses(ctx context.Context, vids []int) (map[int]map[int][]MorphSegment, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(vids))
	for _, v := range vids {
		args = append(args, v)
	}
	rows, err := b.Core.QueryContext(ctx, `
		SELECT w.verse_id, w.position, s.word_id, s.seg_index, s.form, s.pos, s.segment_type, s.root, s.lemma,
		       s.gender, s."number", s."case", s.state, s.aspect, s.voice, s.mood,
		       s.person, s.verb_form, s.syntax_role, s.declinability, s.case_mood, s.gloss
		FROM word_segments s
		JOIN words w ON w.word_id = s.word_id
		WHERE w.verse_id IN (`+placeholders(len(vids))+`)
		ORDER BY w.verse_id, w.position, s.seg_index`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int]map[int][]MorphSegment, len(vids))
	for rows.Next() {
		var vid, pos int
		var s MorphSegment
		if err := rows.Scan(&vid, &pos, &s.WordID, &s.SegIndex, &s.Form, &s.POS, &s.SegmentType, &s.Root, &s.Lemma,
			&s.Gender, &s.Number, &s.Case, &s.State, &s.Aspect, &s.Voice, &s.Mood,
			&s.Person, &s.VerbForm, &s.SyntaxRole, &s.Declinability, &s.CaseMood, &s.Gloss); err != nil {
			return nil, err
		}
		m, ok := out[vid]
		if !ok {
			m = make(map[int][]MorphSegment, 8)
			out[vid] = m
		}
		m[pos] = append(m[pos], s)
	}
	return out, rows.Err()
}

// LookupHits resolves a list of word ids into Hit objects (word + parent
// verse coordinates), preserving the input order. Used by /v2/search to
// avoid the N+1 round-trip dance.
func (b *Bundle) LookupHits(ctx context.Context, wids []int) ([]Hit, error) {
	if len(wids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(wids))
	for _, w := range wids {
		args = append(args, w)
	}
	rows, err := b.Core.QueryContext(ctx,
		"SELECT word_id, verse_id, position, uthmani, simple, indopak, qpc_hafs "+
			"FROM words WHERE word_id IN ("+placeholders(len(wids))+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := make(map[int]Hit, len(wids))
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.WordID, &h.VerseID, &h.Position, &h.Uthmani, &h.Simple, &h.Indopak, &h.QpcHafs); err != nil {
			return nil, err
		}
		s, a := codes.VerseID(h.VerseID).SurahAyah()
		h.Surah = s
		h.Ayah = a
		h.VerseKey = codes.VerseID(h.VerseID).Key()
		byID[h.WordID] = h
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Hit, 0, len(wids))
	for _, w := range wids {
		if h, ok := byID[w]; ok {
			out = append(out, h)
		}
	}
	return out, nil
}

// Hit is one search result enriched with verse coordinates so consumers do
// not need a follow-up call to render a result list.
type Hit struct {
	WordID   int     `json:"word_id"`
	VerseID  int     `json:"verse_id"`
	VerseKey string  `json:"verse_key"`
	Surah    int     `json:"surah"`
	Ayah     int     `json:"ayah"`
	Position int     `json:"position"`
	Uthmani  *string `json:"uthmani,omitempty"`
	Simple   *string `json:"simple,omitempty"`
	Indopak  *string `json:"indopak,omitempty"`
	QpcHafs  *string `json:"qpc_hafs,omitempty"`
}

// GetWordByID resolves a single word + its (verse_id, position).
func (b *Bundle) GetWordByID(ctx context.Context, wid int) (Word, error) {
	var w Word
	row := b.Core.QueryRowContext(ctx,
		"SELECT word_id, verse_id, position, page, line, uthmani, indopak, simple, tajweed, qpc_hafs, code_v1, code_v2, pause_mark "+
			"FROM words WHERE word_id = ?", wid)
	err := row.Scan(&w.WordID, &w.VerseID, &w.Position, &w.Page, &w.Line,
		&w.Uthmani, &w.Indopak, &w.Simple, &w.Tajweed, &w.QpcHafs,
		&w.CodeV1, &w.CodeV2, &w.PauseMark)
	return w, err
}

// ---------------------------------------------------------------------------
// Surahs
// ---------------------------------------------------------------------------

func (b *Bundle) ListSurahs(ctx context.Context) ([]Surah, error) {
	if b.caches != nil && b.caches.Surahs != nil {
		return b.caches.Surahs.GetOrFetch(struct{}{}, func() ([]Surah, error) {
			return b.fetchSurahs(ctx)
		})
	}
	return b.fetchSurahs(ctx)
}

func (b *Bundle) fetchSurahs(ctx context.Context) ([]Surah, error) {
	rows, err := b.Core.QueryContext(ctx,
		"SELECT surah_id, name_arabic, name_simple, name_complex, revelation_place, revelation_order, "+
			"verses_count, bismillah_pre, first_page, last_page FROM surahs ORDER BY surah_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Surah, 0, 114)
	for rows.Next() {
		var s Surah
		var bp int
		if err := rows.Scan(&s.ID, &s.NameArabic, &s.NameSimple, &s.NameComplex,
			&s.RevelationPlace, &s.RevelationOrder, &s.VersesCount, &bp, &s.FirstPage, &s.LastPage); err != nil {
			return nil, err
		}
		s.BismillahPre = bp == 1
		out = append(out, s)
	}
	return out, rows.Err()
}

func (b *Bundle) GetSurah(ctx context.Context, id int) (Surah, error) {
	if b.caches != nil && b.caches.Surah != nil {
		return b.caches.Surah.GetOrFetch(id, func() (Surah, error) {
			return b.fetchSurah(ctx, id)
		})
	}
	return b.fetchSurah(ctx, id)
}

func (b *Bundle) fetchSurah(ctx context.Context, id int) (Surah, error) {
	var s Surah
	var bp int
	row := b.Core.QueryRowContext(ctx,
		"SELECT surah_id, name_arabic, name_simple, name_complex, revelation_place, revelation_order, "+
			"verses_count, bismillah_pre, first_page, last_page FROM surahs WHERE surah_id = ?", id)
	err := row.Scan(&s.ID, &s.NameArabic, &s.NameSimple, &s.NameComplex,
		&s.RevelationPlace, &s.RevelationOrder, &s.VersesCount, &bp, &s.FirstPage, &s.LastPage)
	if err != nil {
		return s, err
	}
	s.BismillahPre = bp == 1
	return s, nil
}

// ---------------------------------------------------------------------------
// Translations
// ---------------------------------------------------------------------------

func (b *Bundle) ListTranslations(ctx context.Context) ([]Translation, error) {
	if b.caches != nil && b.caches.Translations != nil {
		return b.caches.Translations.GetOrFetch(struct{}{}, func() ([]Translation, error) {
			return b.fetchTranslations(ctx)
		})
	}
	return b.fetchTranslations(ctx)
}

func (b *Bundle) fetchTranslations(ctx context.Context) ([]Translation, error) {
	rows, err := b.Translations.QueryContext(ctx,
		"SELECT translation_id, name, language, author, direction FROM translations ORDER BY translation_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Translation, 0, 256)
	for rows.Next() {
		var t Translation
		if err := rows.Scan(&t.ID, &t.Name, &t.Language, &t.Author, &t.Direction); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (b *Bundle) GetTranslationEntry(ctx context.Context, tid int, vid codes.VerseID) (TranslationEntry, error) {
	if b.caches != nil && b.caches.TransEntry != nil {
		return b.caches.TransEntry.GetOrFetch(TransKey{ID: tid, Vid: int(vid)}, func() (TranslationEntry, error) {
			return b.fetchTranslationEntry(ctx, tid, vid)
		})
	}
	return b.fetchTranslationEntry(ctx, tid, vid)
}

func (b *Bundle) fetchTranslationEntry(ctx context.Context, tid int, vid codes.VerseID) (TranslationEntry, error) {
	var textBlob, fnotesBlob []byte
	row := b.Translations.QueryRowContext(ctx,
		"SELECT text_zstd, footnotes_zstd FROM translation_text WHERE translation_id = ? AND verse_id = ?",
		tid, int(vid))
	if err := row.Scan(&textBlob, &fnotesBlob); err != nil {
		return TranslationEntry{}, err
	}
	text, err := b.DecodeTranslationText(tid, textBlob)
	if err != nil {
		return TranslationEntry{}, err
	}
	entry := TranslationEntry{Text: text}
	if len(fnotesBlob) > 0 {
		raw, err := b.DecodePlainZstd(fnotesBlob)
		if err == nil && len(raw) > 0 {
			var fnotes []json.RawMessage
			if err := json.Unmarshal(raw, &fnotes); err == nil {
				entry.Footnotes = fnotes
			}
		}
	}
	return entry, nil
}

// ListTranslationEntries returns multiple verses for one translation, in
// verse_id order. Used for /v2/range/* and /v1 surah verses.
//
// Cache-aware: hits served from the per-(tid,vid) LRU; misses queried in
// one batch and inserted into the cache.
func (b *Bundle) ListTranslationEntries(ctx context.Context, tid int, vids []int) (map[int]TranslationEntry, error) {
	if len(vids) == 0 {
		return nil, nil
	}

	out := make(map[int]TranslationEntry, len(vids))
	var toFetch []int

	if b.caches != nil && b.caches.TransEntry != nil {
		toFetch = make([]int, 0, len(vids))
		for _, vid := range vids {
			if e, ok := b.caches.TransEntry.Get(TransKey{ID: tid, Vid: vid}); ok {
				out[vid] = e
			} else {
				toFetch = append(toFetch, vid)
			}
		}
	} else {
		toFetch = vids
	}

	if len(toFetch) == 0 {
		return out, nil
	}

	q := "SELECT verse_id, text_zstd, footnotes_zstd FROM translation_text WHERE translation_id = ? AND verse_id IN (" +
		placeholders(len(toFetch)) + ")"
	args := make([]any, 0, len(toFetch)+1)
	args = append(args, tid)
	for _, v := range toFetch {
		args = append(args, v)
	}
	rows, err := b.Translations.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var vid int
		var textBlob, fnotesBlob []byte
		if err := rows.Scan(&vid, &textBlob, &fnotesBlob); err != nil {
			return nil, err
		}
		text, err := b.DecodeTranslationText(tid, textBlob)
		if err != nil {
			return nil, err
		}
		entry := TranslationEntry{Text: text}
		if len(fnotesBlob) > 0 {
			raw, err := b.DecodePlainZstd(fnotesBlob)
			if err == nil && len(raw) > 0 {
				var fnotes []json.RawMessage
				if err := json.Unmarshal(raw, &fnotes); err == nil {
					entry.Footnotes = fnotes
				}
			}
		}
		out[vid] = entry
		if b.caches != nil && b.caches.TransEntry != nil {
			b.caches.TransEntry.Add(TransKey{ID: tid, Vid: vid}, entry)
		}
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Tafsirs
// ---------------------------------------------------------------------------

func (b *Bundle) ListTafsirs(ctx context.Context) ([]Tafsir, error) {
	if b.caches != nil && b.caches.Tafsirs != nil {
		return b.caches.Tafsirs.GetOrFetch(struct{}{}, func() ([]Tafsir, error) {
			return b.fetchTafsirs(ctx)
		})
	}
	return b.fetchTafsirs(ctx)
}

func (b *Bundle) fetchTafsirs(ctx context.Context) ([]Tafsir, error) {
	rows, err := b.Tafsirs.QueryContext(ctx,
		"SELECT tafsir_id, name, language, author, type FROM tafsirs ORDER BY tafsir_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Tafsir, 0, 128)
	for rows.Next() {
		var t Tafsir
		if err := rows.Scan(&t.ID, &t.Name, &t.Language, &t.Author, &t.Type); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (b *Bundle) GetTafsirEntry(ctx context.Context, tid int, vid codes.VerseID) (TafsirEntry, error) {
	if b.caches != nil && b.caches.TafsirEntry != nil {
		return b.caches.TafsirEntry.GetOrFetch(TransKey{ID: tid, Vid: int(vid)}, func() (TafsirEntry, error) {
			return b.fetchTafsirEntry(ctx, tid, vid)
		})
	}
	return b.fetchTafsirEntry(ctx, tid, vid)
}

func (b *Bundle) fetchTafsirEntry(ctx context.Context, tid int, vid codes.VerseID) (TafsirEntry, error) {
	var blob []byte
	var groupFrom, groupTo sql.NullInt64
	row := b.Tafsirs.QueryRowContext(ctx,
		"SELECT html_zstd, group_from, group_to FROM tafsir_text WHERE tafsir_id = ? AND verse_id = ?",
		tid, int(vid))
	if err := row.Scan(&blob, &groupFrom, &groupTo); err != nil {
		return TafsirEntry{}, err
	}
	html, err := b.DecodeTafsirHTML(tid, blob)
	if err != nil {
		return TafsirEntry{}, err
	}
	entry := TafsirEntry{VerseID: int(vid), HTML: string(html)}
	if groupFrom.Valid {
		i := int(groupFrom.Int64)
		entry.GroupFrom = &i
	}
	if groupTo.Valid {
		i := int(groupTo.Int64)
		entry.GroupTo = &i
	}
	return entry, nil
}

// ListTafsirEntries returns multiple verses' tafsir entries for one tafsir id.
// Mirrors ListTranslationEntries — used by batched include resolution.
func (b *Bundle) ListTafsirEntries(ctx context.Context, tid int, vids []int) (map[int]TafsirEntry, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	q := "SELECT verse_id, html_zstd, group_from, group_to FROM tafsir_text WHERE tafsir_id = ? AND verse_id IN (" +
		placeholders(len(vids)) + ")"
	args := make([]any, 0, len(vids)+1)
	args = append(args, tid)
	for _, v := range vids {
		args = append(args, v)
	}
	rows, err := b.Tafsirs.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int]TafsirEntry, len(vids))
	for rows.Next() {
		var vid int
		var blob []byte
		var groupFrom, groupTo sql.NullInt64
		if err := rows.Scan(&vid, &blob, &groupFrom, &groupTo); err != nil {
			return nil, err
		}
		html, err := b.DecodeTafsirHTML(tid, blob)
		if err != nil {
			return nil, err
		}
		entry := TafsirEntry{VerseID: vid, HTML: string(html)}
		if groupFrom.Valid {
			i := int(groupFrom.Int64)
			entry.GroupFrom = &i
		}
		if groupTo.Valid {
			i := int(groupTo.Int64)
			entry.GroupTo = &i
		}
		out[vid] = entry
	}
	return out, rows.Err()
}

func (b *Bundle) ListTafsirEntriesForSurah(ctx context.Context, tid, surah int) ([]TafsirEntry, error) {
	rows, err := b.Tafsirs.QueryContext(ctx,
		"SELECT verse_id, html_zstd, group_from, group_to FROM tafsir_text "+
			"WHERE tafsir_id = ? AND verse_id BETWEEN ? AND ? ORDER BY verse_id",
		tid, surah*1000+1, surah*1000+999)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]TafsirEntry, 0, 32)
	for rows.Next() {
		var vid int
		var blob []byte
		var groupFrom, groupTo sql.NullInt64
		if err := rows.Scan(&vid, &blob, &groupFrom, &groupTo); err != nil {
			return nil, err
		}
		html, err := b.DecodeTafsirHTML(tid, blob)
		if err != nil {
			return nil, err
		}
		entry := TafsirEntry{VerseID: vid, HTML: string(html)}
		if groupFrom.Valid {
			i := int(groupFrom.Int64)
			entry.GroupFrom = &i
		}
		if groupTo.Valid {
			i := int(groupTo.Int64)
			entry.GroupTo = &i
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Audio
// ---------------------------------------------------------------------------

func (b *Bundle) ListRecitations(ctx context.Context) ([]Recitation, error) {
	if b.caches != nil && b.caches.Recitations != nil {
		return b.caches.Recitations.GetOrFetch(struct{}{}, func() ([]Recitation, error) {
			return b.fetchRecitations(ctx)
		})
	}
	return b.fetchRecitations(ctx)
}

func (b *Bundle) fetchRecitations(ctx context.Context) ([]Recitation, error) {
	rows, err := b.Audio.QueryContext(ctx,
		"SELECT recitation_id, reciter, name, style, audio_format, url_template, segments_count, files_count, relative_path "+
			"FROM recitations ORDER BY recitation_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Recitation, 0, 256)
	for rows.Next() {
		var r Recitation
		if err := rows.Scan(&r.ID, &r.Reciter, &r.Name, &r.Style, &r.AudioFormat,
			&r.URLTemplate, &r.SegmentsCount, &r.FilesCount, &r.RelativePath); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetAyahAudio returns the playback URL (+ optional segments) for one verse.
func (b *Bundle) GetAyahAudio(ctx context.Context, recitationID int, vid codes.VerseID) (AyahAudio, error) {
	var url string
	var dur sql.NullInt64
	var segs []byte
	row := b.Audio.QueryRowContext(ctx,
		"SELECT audio_url, duration_ms, segments FROM recitation_audio WHERE recitation_id = ? AND verse_id = ?",
		recitationID, int(vid))
	if err := row.Scan(&url, &dur, &segs); err != nil {
		return AyahAudio{}, err
	}
	out := AyahAudio{VerseID: int(vid), URL: url, Segments: unpackSegments(segs)}
	if dur.Valid {
		i := int(dur.Int64)
		out.DurationMs = &i
	}
	return out, nil
}

// ListAyahAudio returns multiple verses' audio metadata for one recitation.
// Used by batched include resolution.
func (b *Bundle) ListAyahAudio(ctx context.Context, recitationID int, vids []int) (map[int]AyahAudio, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	q := "SELECT verse_id, audio_url, duration_ms, segments FROM recitation_audio " +
		"WHERE recitation_id = ? AND verse_id IN (" + placeholders(len(vids)) + ")"
	args := make([]any, 0, len(vids)+1)
	args = append(args, recitationID)
	for _, v := range vids {
		args = append(args, v)
	}
	rows, err := b.Audio.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int]AyahAudio, len(vids))
	for rows.Next() {
		var vid int
		var url string
		var dur sql.NullInt64
		var segs []byte
		if err := rows.Scan(&vid, &url, &dur, &segs); err != nil {
			return nil, err
		}
		entry := AyahAudio{VerseID: vid, URL: url, Segments: unpackSegments(segs)}
		if dur.Valid {
			i := int(dur.Int64)
			entry.DurationMs = &i
		}
		out[vid] = entry
	}
	return out, rows.Err()
}

// ListSegmentsForVerse decodes the packed segments blob for one verse.
func unpackSegments(blob []byte) []AudioSegment {
	if len(blob) == 0 || len(blob)%7 != 0 {
		return nil
	}
	n := len(blob) / 7
	out := make([]AudioSegment, n)
	for i := 0; i < n; i++ {
		off := i * 7
		w := int(blob[off])
		start := int(blob[off+1]) | int(blob[off+2])<<8 | int(blob[off+3])<<16
		end := int(blob[off+4]) | int(blob[off+5])<<8 | int(blob[off+6])<<16
		out[i] = AudioSegment{Word: w, StartMs: start, EndMs: end}
	}
	return out
}

// avoid unused import warning when binary helpers grow.
var _ = binary.LittleEndian

// ---------------------------------------------------------------------------
// Resources (transliteration, surah_info, themes, similar, mutashabihat, fonts)
// ---------------------------------------------------------------------------

func (b *Bundle) GetTransliteration(ctx context.Context, lang string, vid codes.VerseID) (string, bool, error) {
	var text string
	row := b.Resources.QueryRowContext(ctx,
		"SELECT text FROM transliteration_text WHERE lang = ? AND verse_id = ?", lang, int(vid))
	err := row.Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return text, true, nil
}

// ListTransliterationsForVerses returns multi-verse transliteration text for
// one language, keyed by verse_id.
func (b *Bundle) ListTransliterationsForVerses(ctx context.Context, lang string, vids []int) (map[int]string, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(vids)+1)
	args = append(args, lang)
	for _, v := range vids {
		args = append(args, v)
	}
	rows, err := b.Resources.QueryContext(ctx,
		"SELECT verse_id, text FROM transliteration_text WHERE lang = ? AND verse_id IN ("+
			placeholders(len(vids))+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int]string, len(vids))
	for rows.Next() {
		var vid int
		var t string
		if err := rows.Scan(&vid, &t); err != nil {
			return nil, err
		}
		out[vid] = t
	}
	return out, rows.Err()
}

func (b *Bundle) ListTransliterationLangs(ctx context.Context) ([]map[string]any, error) {
	rows, err := b.Resources.QueryContext(ctx, "SELECT lang, name, type FROM transliteration_langs ORDER BY lang")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		var lang, name, typ string
		if err := rows.Scan(&lang, &name, &typ); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"lang": lang, "name": name, "type": typ})
	}
	return out, rows.Err()
}

func (b *Bundle) GetSurahInfo(ctx context.Context, lang string, surah int) (map[string]any, bool, error) {
	var name, text, short sql.NullString
	row := b.Resources.QueryRowContext(ctx,
		"SELECT surah_name, text, short_text FROM surah_info WHERE lang = ? AND surah_id = ?", lang, surah)
	if err := row.Scan(&name, &text, &short); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, err
	}
	out := map[string]any{"surah_number": surah, "lang": lang}
	if name.Valid {
		out["surah_name"] = name.String
	}
	if text.Valid {
		out["text"] = text.String
	}
	if short.Valid {
		out["short_text"] = short.String
	}
	return out, true, nil
}

func (b *Bundle) ListSurahInfoLangs(ctx context.Context) ([]map[string]any, error) {
	if b.caches != nil && b.caches.SurahInfoLangs != nil {
		return b.caches.SurahInfoLangs.GetOrFetch(struct{}{}, func() ([]map[string]any, error) {
			return b.fetchSurahInfoLangs(ctx)
		})
	}
	return b.fetchSurahInfoLangs(ctx)
}

func (b *Bundle) fetchSurahInfoLangs(ctx context.Context) ([]map[string]any, error) {
	rows, err := b.Resources.QueryContext(ctx, "SELECT lang, name FROM surah_info_langs ORDER BY lang")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		var lang, name string
		if err := rows.Scan(&lang, &name); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"lang": lang, "name": name})
	}
	return out, rows.Err()
}

func (b *Bundle) ListThemesForVerse(ctx context.Context, vid codes.VerseID) ([]string, error) {
	rows, err := b.Resources.QueryContext(ctx,
		"SELECT theme FROM ayah_themes WHERE verse_id = ?", int(vid))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListThemesForVerses returns themes per verse_id.
func (b *Bundle) ListThemesForVerses(ctx context.Context, vids []int) (map[int][]string, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(vids))
	for _, v := range vids {
		args = append(args, v)
	}
	rows, err := b.Resources.QueryContext(ctx,
		"SELECT verse_id, theme FROM ayah_themes WHERE verse_id IN ("+placeholders(len(vids))+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int][]string, len(vids))
	for rows.Next() {
		var vid int
		var t string
		if err := rows.Scan(&vid, &t); err != nil {
			return nil, err
		}
		out[vid] = append(out[vid], t)
	}
	return out, rows.Err()
}

// SimilarPair represents a similar-ayah relationship.
type SimilarPair struct {
	VerseID         int    `json:"-"`
	SimilarVerseID  int    `json:"-"`
	Score           *int   `json:"score,omitempty"`
	Coverage        *int   `json:"coverage,omitempty"`
	MatchedCount    *int   `json:"matched_words_count,omitempty"`
	MatchWords      string `json:"match_words,omitempty"` // raw JSON
}

func (b *Bundle) ListSimilarForVerse(ctx context.Context, vid codes.VerseID) ([]SimilarPair, error) {
	rows, err := b.Resources.QueryContext(ctx,
		"SELECT verse_id, similar_verse_id, score, coverage, matched_count, match_words "+
			"FROM similar_ayahs WHERE verse_id = ? ORDER BY score DESC NULLS LAST", int(vid))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SimilarPair, 0)
	for rows.Next() {
		var p SimilarPair
		var mw sql.NullString
		if err := rows.Scan(&p.VerseID, &p.SimilarVerseID, &p.Score, &p.Coverage, &p.MatchedCount, &mw); err != nil {
			return nil, err
		}
		if mw.Valid {
			p.MatchWords = mw.String
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListSimilarForVerses returns similar-ayah relationships per source verse.
func (b *Bundle) ListSimilarForVerses(ctx context.Context, vids []int) (map[int][]SimilarPair, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(vids))
	for _, v := range vids {
		args = append(args, v)
	}
	rows, err := b.Resources.QueryContext(ctx,
		"SELECT verse_id, similar_verse_id, score, coverage, matched_count, match_words "+
			"FROM similar_ayahs WHERE verse_id IN ("+placeholders(len(vids))+
			") ORDER BY verse_id, score DESC NULLS LAST", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int][]SimilarPair, len(vids))
	for rows.Next() {
		var p SimilarPair
		var mw sql.NullString
		if err := rows.Scan(&p.VerseID, &p.SimilarVerseID, &p.Score, &p.Coverage, &p.MatchedCount, &mw); err != nil {
			return nil, err
		}
		if mw.Valid {
			p.MatchWords = mw.String
		}
		out[p.VerseID] = append(out[p.VerseID], p)
	}
	return out, rows.Err()
}

// MutashabihatPair pairs source/match verses.
type MutashabihatPair struct {
	VerseID         int    `json:"-"`
	MatchedVerseID  int    `json:"-"`
	MatchPositions  string `json:"match_positions,omitempty"` // raw JSON
}

func (b *Bundle) ListMutashabihatForVerse(ctx context.Context, vid codes.VerseID) ([]MutashabihatPair, error) {
	rows, err := b.Resources.QueryContext(ctx,
		"SELECT verse_id, matched_verse_id, match_positions FROM mutashabihat WHERE verse_id = ?", int(vid))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MutashabihatPair, 0)
	for rows.Next() {
		var p MutashabihatPair
		var mp sql.NullString
		if err := rows.Scan(&p.VerseID, &p.MatchedVerseID, &mp); err != nil {
			return nil, err
		}
		if mp.Valid {
			p.MatchPositions = mp.String
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListMutashabihatForVerses returns mutashabihat pairs per source verse.
func (b *Bundle) ListMutashabihatForVerses(ctx context.Context, vids []int) (map[int][]MutashabihatPair, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(vids))
	for _, v := range vids {
		args = append(args, v)
	}
	rows, err := b.Resources.QueryContext(ctx,
		"SELECT verse_id, matched_verse_id, match_positions FROM mutashabihat WHERE verse_id IN ("+
			placeholders(len(vids))+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int][]MutashabihatPair, len(vids))
	for rows.Next() {
		var p MutashabihatPair
		var mp sql.NullString
		if err := rows.Scan(&p.VerseID, &p.MatchedVerseID, &mp); err != nil {
			return nil, err
		}
		if mp.Valid {
			p.MatchPositions = mp.String
		}
		out[p.VerseID] = append(out[p.VerseID], p)
	}
	return out, rows.Err()
}

// GetVerseTextsBatch returns texts for many verse ids in one query, keyed by
// verse_id. Used by the verse-list endpoints when text projection is on.
//
// Cache-aware: hits served from cache, misses queried in one batch and
// populated. On a fully warm cache, no SQL is issued.
func (b *Bundle) GetVerseTextsBatch(ctx context.Context, vids []int) (map[int]VerseTexts, error) {
	if len(vids) == 0 {
		return nil, nil
	}
	out := make(map[int]VerseTexts, len(vids))
	var toFetch []int

	if b.caches != nil && b.caches.VerseTexts != nil {
		toFetch = make([]int, 0, len(vids))
		for _, id := range vids {
			if t, ok := b.caches.VerseTexts.Get(codes.VerseID(id)); ok {
				out[id] = t
			} else {
				toFetch = append(toFetch, id)
			}
		}
	} else {
		toFetch = vids
	}

	if len(toFetch) == 0 {
		return out, nil
	}

	args := make([]any, 0, len(toFetch))
	for _, v := range toFetch {
		args = append(args, v)
	}
	rows, err := b.Core.QueryContext(ctx,
		"SELECT verse_id, uthmani, simple, indopak, tajweed, qpc_hafs FROM verse_text WHERE verse_id IN ("+
			placeholders(len(toFetch))+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var vid int
		var t VerseTexts
		if err := rows.Scan(&vid, &t.Uthmani, &t.Simple, &t.Indopak, &t.Tajweed, &t.QpcHafs); err != nil {
			return nil, err
		}
		out[vid] = t
		if b.caches != nil && b.caches.VerseTexts != nil {
			b.caches.VerseTexts.Set(codes.VerseID(vid), t)
		}
	}
	return out, rows.Err()
}

// ListVerseMetaByIDs returns meta rows for an explicit list of verse ids,
// preserving the order of the input slice. Missing ids are returned in `missing`.
//
// When the VerseMeta cache is attached, it is consulted first; only the
// remaining ids hit SQL, and the fresh rows are cached for subsequent calls.
// On a fully warm cache this resolves entirely in-memory.
func (b *Bundle) ListVerseMetaByIDs(ctx context.Context, vids []int) (verses []VerseMeta, missing []int, err error) {
	if len(vids) == 0 {
		return nil, nil, nil
	}

	byID := make(map[int]VerseMeta, len(vids))
	var toFetch []int

	// Cache phase.
	if b.caches != nil && b.caches.VerseMeta != nil {
		toFetch = make([]int, 0, len(vids))
		for _, id := range vids {
			if v, ok := b.caches.VerseMeta.Get(codes.VerseID(id)); ok {
				byID[id] = v
			} else {
				toFetch = append(toFetch, id)
			}
		}
	} else {
		toFetch = vids
	}

	// SQL phase — only the misses.
	if len(toFetch) > 0 {
		args := make([]any, 0, len(toFetch))
		for _, v := range toFetch {
			args = append(args, v)
		}
		rows, err := b.Core.QueryContext(ctx,
			"SELECT "+verseMetaCols+" FROM verses WHERE verse_id IN ("+placeholders(len(toFetch))+")", args...)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		for rows.Next() {
			v, err := scanVerseMeta(rows.Scan)
			if err != nil {
				return nil, nil, err
			}
			byID[v.VerseID] = v
			if b.caches != nil && b.caches.VerseMeta != nil {
				b.caches.VerseMeta.Set(codes.VerseID(v.VerseID), v)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}

	// Reorder to match input.
	verses = make([]VerseMeta, 0, len(vids))
	for _, id := range vids {
		if v, ok := byID[id]; ok {
			verses = append(verses, v)
		} else {
			missing = append(missing, id)
		}
	}
	return verses, missing, nil
}

// ---------------------------------------------------------------------------
// Fonts (catalog only — binaries are served via CDN, see internal/cdn)
// ---------------------------------------------------------------------------

// FontCatalogEntry mirrors a row in resources.db:fonts.
type FontCatalogEntry struct {
	ID        string   `json:"id"`
	DetailURL *string  `json:"detail_url,omitempty"`
	Files     []string `json:"-"`
}

// ListFonts returns the full font catalog (~5k file refs across ~10 ids).
func (b *Bundle) ListFonts(ctx context.Context) ([]FontCatalogEntry, error) {
	rows, err := b.Resources.QueryContext(ctx,
		"SELECT font_id, detail_url, files_json FROM fonts ORDER BY font_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]FontCatalogEntry, 0, 16)
	for rows.Next() {
		var e FontCatalogEntry
		var filesJSON string
		if err := rows.Scan(&e.ID, &e.DetailURL, &filesJSON); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(filesJSON), &e.Files)
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetFont returns one font catalog entry, or sql.ErrNoRows.
func (b *Bundle) GetFont(ctx context.Context, fontID string) (FontCatalogEntry, error) {
	var e FontCatalogEntry
	var filesJSON string
	row := b.Resources.QueryRowContext(ctx,
		"SELECT font_id, detail_url, files_json FROM fonts WHERE font_id = ?", fontID)
	if err := row.Scan(&e.ID, &e.DetailURL, &filesJSON); err != nil {
		return e, err
	}
	_ = json.Unmarshal([]byte(filesJSON), &e.Files)
	return e, nil
}

// ---------------------------------------------------------------------------
// Word translations
// ---------------------------------------------------------------------------

// wordTLTable mirrors the Python builder's _word_tl_table sanitization:
// lower-case + non-[a-z0-9_] → '_'.
func wordTLTable(lang string) string {
	var b strings.Builder
	b.Grow(len("word_tl_") + len(lang))
	b.WriteString("word_tl_")
	for _, r := range lang {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// GetWordTranslations resolves word-level translations for a list of word
// ids in one query. Wave 3.3: prefers the per-language `word_tl_<lang>`
// table (one small B-tree, no lang discriminator); falls back to the
// legacy wide `word_translation_text` table when the per-lang table
// doesn't exist (pre-3.3 corpus).
func (b *Bundle) GetWordTranslations(ctx context.Context, lang string, wordIDs []int) (map[int]string, error) {
	if len(wordIDs) == 0 {
		return nil, nil
	}
	out, err := b.queryWordTLPerLang(ctx, lang, wordIDs)
	if err == nil && out != nil {
		return out, nil
	}
	if err != nil && !strings.Contains(err.Error(), "no such table") {
		return nil, err
	}
	// Fallback to legacy table.
	q := "SELECT word_id, text FROM word_translation_text WHERE lang = ? AND word_id IN (" +
		placeholders(len(wordIDs)) + ")"
	args := make([]any, 0, len(wordIDs)+1)
	args = append(args, lang)
	for _, w := range wordIDs {
		args = append(args, w)
	}
	rows, err := b.Translations.QueryContext(ctx, q, args...)
	if err != nil {
		// pre-3.0 corpus may even be missing the legacy table; treat as
		// empty rather than 500.
		if strings.Contains(err.Error(), "no such table") {
			return map[int]string{}, nil
		}
		return nil, err
	}
	defer rows.Close()
	res := make(map[int]string, len(wordIDs))
	for rows.Next() {
		var wid int
		var text string
		if err := rows.Scan(&wid, &text); err != nil {
			return nil, err
		}
		res[wid] = text
	}
	return res, rows.Err()
}

func (b *Bundle) queryWordTLPerLang(ctx context.Context, lang string, wordIDs []int) (map[int]string, error) {
	tbl := wordTLTable(lang)
	q := "SELECT word_id, text FROM " + tbl + " WHERE word_id IN (" + placeholders(len(wordIDs)) + ")"
	args := make([]any, 0, len(wordIDs))
	for _, w := range wordIDs {
		args = append(args, w)
	}
	rows, err := b.Translations.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int]string, len(wordIDs))
	for rows.Next() {
		var wid int
		var text string
		if err := rows.Scan(&wid, &text); err != nil {
			return nil, err
		}
		out[wid] = text
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func placeholders(n int) string {
	if n == 0 {
		return ""
	}
	out := make([]byte, 0, n*2-1)
	for i := 0; i < n; i++ {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, '?')
	}
	return string(out)
}

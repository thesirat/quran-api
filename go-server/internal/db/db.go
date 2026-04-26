// Package db opens the read-only SQLite corpora and exposes typed query
// helpers. Each database is opened once with mmap on, WAL off (we never
// write), and held for the process lifetime.
package db

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
	_ "github.com/mattn/go-sqlite3"

	"github.com/vendelieu/quran-api/internal/cache"
	"github.com/vendelieu/quran-api/internal/codes"
)

// Bundle is the set of corpus DBs the API needs at runtime.
type Bundle struct {
	Core         *sql.DB
	Translations *sql.DB
	Tafsirs      *sql.DB
	Audio        *sql.DB
	Resources    *sql.DB

	// CorpusVersion is read from core.db:meta at Open time. Used for ETag
	// generation, /v2/health, and per-list-response meta.
	CorpusVersion string
	BuiltAt       string

	// Bismillah is the QPC-Hafs script form of "In the name of Allah…",
	// derived once at Open time from verse_text 1:1 with the trailing
	// verse-end marker removed. Used by Surah responses when
	// bismillah_pre is true.
	Bismillah string

	dictsMu      sync.RWMutex
	dicts        map[int]*zstd.Decoder // per-translation dict-aware decoder
	tafsirDicts  map[int]*zstd.Decoder // per-tafsir dict-aware decoder
	plain        *zstd.Decoder         // dict-less decoder

	// Caches (optional). Attached by AttachCaches; nil-safe at call sites.
	caches *Caches
}

// Caches holds optional in-process read-through caches for hot Bundle
// methods. Construct via NewCaches in main and attach with Bundle.AttachCaches.
//
// All fields may be nil — methods that depend on a particular cache will
// fall through to the underlying SQL query when its cache field is nil.
type Caches struct {
	VerseMeta  *cache.Memo[codes.VerseID, VerseMeta]
	VerseTexts *cache.Memo[codes.VerseID, VerseTexts]
	Range      *cache.Memo[string, []VerseMeta]            // key = field+":"+n
	Surah      *cache.Memo[int, Surah]                     // single-row
	Surahs     *cache.Memo[struct{}, []Surah]              // ListSurahs result
	Translations *cache.Memo[struct{}, []Translation]      // ListTranslations
	Tafsirs      *cache.Memo[struct{}, []Tafsir]           // ListTafsirs
	Recitations  *cache.Memo[struct{}, []Recitation]       // ListRecitations
	SurahInfoLangs *cache.Memo[struct{}, []map[string]any] // ListSurahInfoLangs

	// LRU-evicted, unbounded keyspaces.
	TransEntry  *cache.LRU[TransKey, TranslationEntry]
	TafsirEntry *cache.LRU[TransKey, TafsirEntry]
}

// TransKey is the composite key used by translation-entry and tafsir-entry
// caches: a (resource_id, verse_id) tuple.
type TransKey struct {
	ID  int
	Vid int
}

// AttachCaches enables in-process caching. Pass nil to detach.
func (b *Bundle) AttachCaches(c *Caches) { b.caches = c }

// VerifyManifestSignature, when set, is invoked at the end of Open with the
// path to dist/manifest.json. Returning a non-nil error aborts startup —
// fail-closed by design. Default (nil) skips verification, preserving
// backward-compat with existing deployments that don't ship a signature.
//
// Wire a real implementation from main.go / a sigstore-cosign client; the
// db package stays free of the cosign dep tree.
var VerifyManifestSignature func(manifestPath string) error

// Open opens every component of the corpus from disk. Missing files cause an
// error — the API would not be useful without them.
func Open(distDir string) (*Bundle, error) {
	open := func(name string) (*sql.DB, error) {
		path := filepath.Join(distDir, name)
		// mmap_size is bounded by the file size; SQLite docs say setting it
		// larger than the file is harmless. 1 GiB is plenty for the largest db.
		dsn := "file:" + url.QueryEscape(path) + "?" +
			"mode=ro" +
			"&cache=shared" +
			"&_query_only=1" +
			"&_mmap_size=1073741824" +
			"&_temp_store=2" +
			"&_journal_mode=OFF"
		db, err := sql.Open("sqlite3", dsn)
		if err != nil {
			return nil, fmt.Errorf("open %s: %w", path, err)
		}
		// Connection pool sized for an HTTP workload; SQLite prefers a small,
		// stable pool with shared cache.
		db.SetMaxOpenConns(8)
		db.SetMaxIdleConns(8)
		if err := db.Ping(); err != nil {
			db.Close()
			return nil, fmt.Errorf("ping %s: %w", path, err)
		}
		return db, nil
	}

	// Wave 3.1: prefer the consolidated quran.db when present. It contains
	// every table from core+audio+resources+translations behind one mmap
	// region + one connection pool, so a multi-include verse query touches
	// adjacent pages instead of fanning across 4 separate caches.
	//
	// Backward-compat: if quran.db is absent, fall through to the original
	// 5-file layout. Tafsirs.db is always loaded separately — it's the cold
	// giant and benefits from independent eviction control.
	var core, trans, audio, resources *sql.DB
	consolidated := filepath.Join(distDir, "quran.db")
	if _, statErr := os.Stat(consolidated); statErr == nil {
		merged, err := open("quran.db")
		if err != nil {
			return nil, err
		}
		// Bump pool: 16 instead of the default 8 because the four logical
		// DBs now share one *sql.DB. Read-only mmap means contention is low.
		merged.SetMaxOpenConns(16)
		merged.SetMaxIdleConns(16)
		core, trans, audio, resources = merged, merged, merged, merged
	} else {
		var err error
		core, err = open("core.db")
		if err != nil {
			return nil, err
		}
		trans, err = open("translations.db")
		if err != nil {
			return nil, err
		}
		audio, err = open("audio.db")
		if err != nil {
			return nil, err
		}
		resources, err = open("resources.db")
		if err != nil {
			return nil, err
		}
	}
	tafs, err := open("tafsirs.db")
	if err != nil {
		return nil, err
	}

	plain, err := zstd.NewReader(nil)
	if err != nil {
		return nil, fmt.Errorf("zstd init: %w", err)
	}

	b := &Bundle{
		Core:         core,
		Translations: trans,
		Tafsirs:      tafs,
		Audio:        audio,
		Resources:    resources,
		dicts:        make(map[int]*zstd.Decoder),
		tafsirDicts:  make(map[int]*zstd.Decoder),
		plain:        plain,
	}
	b.CorpusVersion, b.BuiltAt = readCoreMeta(core)
	b.Bismillah = readBismillah(core)

	if VerifyManifestSignature != nil {
		manifest := filepath.Join(distDir, "manifest.json")
		if err := VerifyManifestSignature(manifest); err != nil {
			b.Close()
			return nil, fmt.Errorf("manifest signature: %w", err)
		}
	}
	return b, nil
}

// readBismillah derives the Bismillah text from verse 1:1 (qpc_hafs script),
// stripped of its trailing verse-end marker.
func readBismillah(core *sql.DB) string {
	var t string
	if err := core.QueryRow(
		"SELECT qpc_hafs FROM verse_text WHERE verse_id = 1001").Scan(&t); err != nil {
		return ""
	}
	// Verse-end marker is U+06DD (ARABIC END OF AYAH) typically preceded by
	// a space. Strip both forms so we always get a clean header line.
	t = strings.TrimRight(t, " ۝")
	return t
}

// readCoreMeta best-effort loads the corpus_version + built_at strings from
// the meta table. Missing rows just yield empty strings; the API stays usable
// (only ETag freshness is degraded).
func readCoreMeta(core *sql.DB) (version, builtAt string) {
	rows, err := core.Query("SELECT k, v FROM meta")
	if err != nil {
		return "", ""
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return version, builtAt
		}
		switch k {
		case "corpus_version":
			version = v
		case "built_at":
			builtAt = v
		}
	}
	return version, builtAt
}

// Close releases all underlying handles.
// Close releases all underlying handles. Wave 3.1: when the consolidated
// quran.db is in use, Core/Translations/Audio/Resources alias the same
// *sql.DB — dedupe before Close to avoid the double-close panic.
func (b *Bundle) Close() error {
	var errs []error
	seen := map[*sql.DB]struct{}{}
	for _, h := range []*sql.DB{b.Core, b.Translations, b.Tafsirs, b.Audio, b.Resources} {
		if h == nil {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		if err := h.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// translationDecoder returns a zstd decoder primed with the per-translation
// dictionary. The first call for a tid does the lookup + builder; subsequent
// calls hit the in-memory map.
func (b *Bundle) translationDecoder(tid int) (*zstd.Decoder, error) {
	b.dictsMu.RLock()
	dec, ok := b.dicts[tid]
	b.dictsMu.RUnlock()
	if ok {
		return dec, nil
	}

	var blob []byte
	err := b.Translations.QueryRow(
		"SELECT dict_blob FROM translation_dicts WHERE translation_id = ?",
		tid,
	).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		// No trained dict — use the plain decoder.
		b.dictsMu.Lock()
		b.dicts[tid] = b.plain
		b.dictsMu.Unlock()
		return b.plain, nil
	}
	if err != nil {
		return nil, err
	}
	d, err := zstd.NewReader(nil, zstd.WithDecoderDicts(blob))
	if err != nil {
		return nil, err
	}
	b.dictsMu.Lock()
	b.dicts[tid] = d
	b.dictsMu.Unlock()
	return d, nil
}

// DecodeTranslationText decompresses a translation_text.text_zstd blob.
func (b *Bundle) DecodeTranslationText(tid int, blob []byte) (string, error) {
	if len(blob) == 0 {
		return "", nil
	}
	dec, err := b.translationDecoder(tid)
	if err != nil {
		return "", err
	}
	out, err := dec.DecodeAll(blob, nil)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// DecodePlainZstd decompresses a generic zstd blob (footnotes; legacy
// tafsir blobs from a corpus build that didn't run dict training).
func (b *Bundle) DecodePlainZstd(blob []byte) ([]byte, error) {
	if len(blob) == 0 {
		return nil, nil
	}
	return b.plain.DecodeAll(blob, nil)
}

// tafsirDecoder returns a zstd decoder primed with the per-tafsir dictionary
// trained at build time. First call for a tid does the lookup + builder;
// subsequent calls hit the in-memory map. Tafsirs without a trained dict
// (or a corpus build that predates the dict-training change) get the
// shared dict-less decoder.
func (b *Bundle) tafsirDecoder(tid int) (*zstd.Decoder, error) {
	b.dictsMu.RLock()
	dec, ok := b.tafsirDicts[tid]
	b.dictsMu.RUnlock()
	if ok {
		return dec, nil
	}

	var blob []byte
	err := b.Tafsirs.QueryRow(
		"SELECT dict_blob FROM tafsir_dicts WHERE tafsir_id = ?", tid,
	).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		b.dictsMu.Lock()
		b.tafsirDicts[tid] = b.plain
		b.dictsMu.Unlock()
		return b.plain, nil
	}
	if err != nil {
		// Pre-2.10 corpus has no tafsir_dicts table at all. Treat as "no dict"
		// rather than failing — the SQL error string is a stable signal here.
		if strings.Contains(err.Error(), "no such table") {
			b.dictsMu.Lock()
			b.tafsirDicts[tid] = b.plain
			b.dictsMu.Unlock()
			return b.plain, nil
		}
		return nil, err
	}
	d, err := zstd.NewReader(nil, zstd.WithDecoderDicts(blob))
	if err != nil {
		return nil, err
	}
	b.dictsMu.Lock()
	b.tafsirDicts[tid] = d
	b.dictsMu.Unlock()
	return d, nil
}

// DecodeTafsirHTML decompresses a tafsir_text.html_zstd blob using the
// per-tafsir trained dictionary when one is available.
func (b *Bundle) DecodeTafsirHTML(tid int, blob []byte) ([]byte, error) {
	if len(blob) == 0 {
		return nil, nil
	}
	dec, err := b.tafsirDecoder(tid)
	if err != nil {
		return nil, err
	}
	return dec.DecodeAll(blob, nil)
}

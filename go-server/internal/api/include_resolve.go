package api

import (
	"context"
	"database/sql"
	"errors"

	"github.com/vendelieu/quran-api/internal/codes"
	"github.com/vendelieu/quran-api/internal/db"
)

// resolveSingle fills the include-driven sibling fields on `out` for a single
// verse. Caller has already populated VerseMeta and (optionally) Text.
//
// Missing siblings (e.g. translation/tafsir entry not present for this verse)
// are silently omitted from the output map — they're not errors. Real DB
// errors propagate up so the handler can return 500.
func (s *Server) resolveSingle(ctx context.Context, vid codes.VerseID, spec includeSpec, ts textSpec, out *db.VerseFull) error {
	if spec.Words {
		words, err := s.DB.ListWordsForVerse(ctx, vid)
		if err != nil {
			return err
		}
		applyWordTextSpec(words, ts)
		out.Words = words
	}
	if spec.Morphology {
		m, err := s.DB.ListMorphologyForVerse(ctx, vid)
		if err != nil {
			return err
		}
		out.Morphology = m
	}
	if spec.Themes {
		themes, err := s.DB.ListThemesForVerse(ctx, vid)
		if err != nil {
			return err
		}
		out.Themes = themes
	}
	if spec.Similar {
		pairs, err := s.DB.ListSimilarForVerse(ctx, vid)
		if err != nil {
			return err
		}
		out.Similar = pairs
	}
	if spec.Mutashabihat {
		pairs, err := s.DB.ListMutashabihatForVerse(ctx, vid)
		if err != nil {
			return err
		}
		out.Mutashabihat = pairs
	}
	for _, tid := range spec.Translations {
		entry, err := s.DB.GetTranslationEntry(ctx, tid, vid)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if out.Translations == nil {
			out.Translations = make(map[int]db.TranslationEntry, len(spec.Translations))
		}
		out.Translations[tid] = entry
	}
	for _, tid := range spec.Tafsirs {
		entry, err := s.DB.GetTafsirEntry(ctx, tid, vid)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if out.Tafsirs == nil {
			out.Tafsirs = make(map[int]db.TafsirEntry, len(spec.Tafsirs))
		}
		out.Tafsirs[tid] = entry
	}
	for _, rid := range spec.Audios {
		entry, err := s.DB.GetAyahAudio(ctx, rid, vid)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if out.Audios == nil {
			out.Audios = make(map[int]db.AyahAudio, len(spec.Audios))
		}
		out.Audios[rid] = entry
	}
	for _, lang := range spec.Transliterations {
		text, ok, err := s.DB.GetTransliteration(ctx, lang, vid)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if out.Transliterations == nil {
			out.Transliterations = make(map[string]string, len(spec.Transliterations))
		}
		out.Transliterations[lang] = text
	}
	return nil
}

// resolveBatch fans out one batched query per include token across all the
// verses in `metas`, then writes results back into a parallel slice of
// VerseFull values.
//
// Use this for /range, /surah/:id/verses, /verses bulk — it minimises DB
// round-trips compared with calling resolveSingle in a loop.
func (s *Server) resolveBatch(ctx context.Context, metas []db.VerseMeta, spec includeSpec, ts textSpec) ([]db.VerseFull, error) {
	out := make([]db.VerseFull, len(metas))
	if len(metas) == 0 {
		return out, nil
	}
	vids := make([]int, len(metas))
	for i, m := range metas {
		vids[i] = m.VerseID
		out[i].VerseMeta = m
	}

	// 1. Verse texts (skipped when ?text=none).
	if !ts.None {
		texts, err := s.DB.GetVerseTextsBatch(ctx, vids)
		if err != nil {
			return nil, err
		}
		for i, m := range metas {
			t, ok := texts[m.VerseID]
			if !ok {
				continue
			}
			out[i].Text = applyTextSpec(t, ts)
		}
	}

	// 2. Words.
	if spec.Words {
		byVID, err := s.DB.ListWordsForVerses(ctx, vids)
		if err != nil {
			return nil, err
		}
		for i, m := range metas {
			ws := byVID[m.VerseID]
			if len(ws) > 0 {
				applyWordTextSpec(ws, ts)
				out[i].Words = ws
			}
		}
	}

	// 3. Morphology.
	if spec.Morphology {
		byVID, err := s.DB.ListMorphologyForVerses(ctx, vids)
		if err != nil {
			return nil, err
		}
		for i, m := range metas {
			if mm, ok := byVID[m.VerseID]; ok {
				out[i].Morphology = mm
			}
		}
	}

	// 4. Themes.
	if spec.Themes {
		byVID, err := s.DB.ListThemesForVerses(ctx, vids)
		if err != nil {
			return nil, err
		}
		for i, m := range metas {
			if th, ok := byVID[m.VerseID]; ok {
				out[i].Themes = th
			}
		}
	}

	// 5. Similar.
	if spec.Similar {
		byVID, err := s.DB.ListSimilarForVerses(ctx, vids)
		if err != nil {
			return nil, err
		}
		for i, m := range metas {
			if sp, ok := byVID[m.VerseID]; ok {
				out[i].Similar = sp
			}
		}
	}

	// 6. Mutashabihat.
	if spec.Mutashabihat {
		byVID, err := s.DB.ListMutashabihatForVerses(ctx, vids)
		if err != nil {
			return nil, err
		}
		for i, m := range metas {
			if mp, ok := byVID[m.VerseID]; ok {
				out[i].Mutashabihat = mp
			}
		}
	}

	// 7. Translations (one batched query per requested tid).
	for _, tid := range spec.Translations {
		entries, err := s.DB.ListTranslationEntries(ctx, tid, vids)
		if err != nil {
			return nil, err
		}
		for i, m := range metas {
			e, ok := entries[m.VerseID]
			if !ok {
				continue
			}
			if out[i].Translations == nil {
				out[i].Translations = make(map[int]db.TranslationEntry, len(spec.Translations))
			}
			out[i].Translations[tid] = e
		}
	}

	// 8. Tafsirs.
	for _, tid := range spec.Tafsirs {
		entries, err := s.DB.ListTafsirEntries(ctx, tid, vids)
		if err != nil {
			return nil, err
		}
		for i, m := range metas {
			e, ok := entries[m.VerseID]
			if !ok {
				continue
			}
			if out[i].Tafsirs == nil {
				out[i].Tafsirs = make(map[int]db.TafsirEntry, len(spec.Tafsirs))
			}
			out[i].Tafsirs[tid] = e
		}
	}

	// 9. Audios.
	for _, rid := range spec.Audios {
		entries, err := s.DB.ListAyahAudio(ctx, rid, vids)
		if err != nil {
			return nil, err
		}
		for i, m := range metas {
			e, ok := entries[m.VerseID]
			if !ok {
				continue
			}
			if out[i].Audios == nil {
				out[i].Audios = make(map[int]db.AyahAudio, len(spec.Audios))
			}
			out[i].Audios[rid] = e
		}
	}

	// 10. Transliterations.
	for _, lang := range spec.Transliterations {
		entries, err := s.DB.ListTransliterationsForVerses(ctx, lang, vids)
		if err != nil {
			return nil, err
		}
		for i, m := range metas {
			t, ok := entries[m.VerseID]
			if !ok {
				continue
			}
			if out[i].Transliterations == nil {
				out[i].Transliterations = make(map[string]string, len(spec.Transliterations))
			}
			out[i].Transliterations[lang] = t
		}
	}

	return out, nil
}

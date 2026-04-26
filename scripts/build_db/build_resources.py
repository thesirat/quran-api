"""
resources.db — small / mostly-static auxiliary corpora.

Includes:
    transliterations (verse-level + word-by-word)
    surah_info (per-language descriptions)
    ayah themes
    similar ayahs / mutashabihat
    mushaf-layout pages
    fonts catalog
    topics

Output: dist/resources.db
"""
from __future__ import annotations

import json
import os
import sqlite3
from pathlib import Path

from .common import (
    DATA_ROOT,
    finalize_db,
    maybe_read_json,
    open_db,
    parse_verse_key,
    step,
    verse_id,
)

SCHEMA = """
-- Transliteration: a single table keyed by (lang, verse_id), word-level via word_id.
CREATE TABLE transliteration_langs (
  lang   TEXT PRIMARY KEY,
  name   TEXT,
  type   TEXT NOT NULL                  -- 'ayah' | 'word'
);
CREATE TABLE transliteration_text (
  lang     TEXT NOT NULL,
  verse_id INTEGER NOT NULL,
  text     TEXT NOT NULL,
  PRIMARY KEY (lang, verse_id)
) WITHOUT ROWID;

-- Wave 3.2: FTS5 over the most-used transliteration so callers can search
-- "ar-rahmaan" or "bismillah" without typing Arabic. We index a single
-- canonical lang ("transliteration") to keep size bounded; the wider
-- search would otherwise add 6.2k rows per language × 7 langs.
CREATE VIRTUAL TABLE translit_fts USING fts5(
  text,
  verse_id UNINDEXED,
  content='',
  tokenize='porter unicode61 remove_diacritics 2'
);

-- Surah info (descriptions / themes per surah, per language)
CREATE TABLE surah_info_langs (
  lang TEXT PRIMARY KEY,
  name TEXT
);
CREATE TABLE surah_info (
  lang       TEXT NOT NULL,
  surah_id   INTEGER NOT NULL,
  surah_name TEXT,
  text       TEXT,
  short_text TEXT,
  PRIMARY KEY (lang, surah_id)
) WITHOUT ROWID;

-- Ayah themes (one row per (verse, theme) pair derived from ranges)
CREATE TABLE ayah_themes (
  verse_id INTEGER NOT NULL,
  theme    TEXT NOT NULL,
  keywords TEXT
);
CREATE INDEX ayah_themes_by_verse ON ayah_themes(verse_id);

-- Similar ayahs (verse_id A → verse_id B with score / coverage)
CREATE TABLE similar_ayahs (
  verse_id        INTEGER NOT NULL,
  similar_verse_id INTEGER NOT NULL,
  score           INTEGER,
  coverage        INTEGER,
  matched_count   INTEGER,
  match_words     TEXT,
  PRIMARY KEY (verse_id, similar_verse_id)
) WITHOUT ROWID;
CREATE INDEX similar_ayahs_by_target ON similar_ayahs(similar_verse_id);

-- Mutashabihat (paired phrases)
CREATE TABLE mutashabihat (
  verse_id     INTEGER NOT NULL,
  matched_verse_id INTEGER NOT NULL,
  match_positions TEXT,                  -- JSON array: [start, end]
  PRIMARY KEY (verse_id, matched_verse_id)
) WITHOUT ROWID;

-- Mushaf layouts (one row per layout × line)
CREATE TABLE mushaf_layouts (
  layout_id  TEXT NOT NULL,              -- filename stem (e.g. 'kfgqpc_v4_layout_1441h_print')
  page       INTEGER NOT NULL,
  line_no    INTEGER NOT NULL,
  line_type  TEXT,                       -- 'ayah' | 'surah_name' | 'basmallah'
  is_centered INTEGER,
  first_word_id INTEGER,
  last_word_id  INTEGER,
  surah_number  INTEGER,
  PRIMARY KEY (layout_id, page, line_no)
) WITHOUT ROWID;

-- Fonts catalog (binaries themselves stay on R2/CDN)
CREATE TABLE fonts (
  font_id    TEXT PRIMARY KEY,
  detail_url TEXT,
  files_json TEXT NOT NULL                -- JSON array of filenames
);

-- Topics (a curated list of themes pointing to verse keys)
CREATE TABLE topics (
  slug TEXT PRIMARY KEY,
  name TEXT NOT NULL
);
CREATE TABLE topic_verses (
  topic_slug TEXT NOT NULL,
  verse_id   INTEGER NOT NULL,
  PRIMARY KEY (topic_slug, verse_id)
) WITHOUT ROWID;
"""


def _populate_transliteration(conn: sqlite3.Connection) -> None:
    base = DATA_ROOT / "transliteration"
    if not base.exists():
        return
    catalog = maybe_read_json("transliteration/index.json") or []

    cat_rows: list[tuple] = []
    seen_langs: set[str] = set()
    for entry in catalog:
        lang = entry.get("lang") or entry.get("name")
        if not isinstance(lang, str):
            continue
        if lang in seen_langs:
            continue
        seen_langs.add(lang)
        cat_rows.append((lang, entry.get("name") or lang, entry.get("type") or "ayah"))

    # Always import every file present so missing-from-index files still work.
    for fname in sorted(os.listdir(base)):
        if not fname.endswith(".json") or fname == "index.json":
            continue
        stem = fname[:-5]
        kind = "word" if any(x in stem.lower() for x in ("wbw", "word_by_word")) else "ayah"
        if stem not in seen_langs:
            seen_langs.add(stem)
            cat_rows.append((stem, stem, kind))
    if cat_rows:
        conn.executemany(
            "INSERT OR REPLACE INTO transliteration_langs (lang, name, type) VALUES (?,?,?)",
            cat_rows,
        )

    # Insert verse-level transliterations only (word-level joins to word_id table — separate concern).
    rows: list[tuple] = []
    for fname in sorted(os.listdir(base)):
        if not fname.endswith(".json") or fname == "index.json":
            continue
        stem = fname[:-5]
        if any(x in stem.lower() for x in ("wbw", "word_by_word")):
            continue                # word-level handled via word_translation pipeline if desired
        with open(base / fname, encoding="utf-8") as f:
            data = json.load(f)
        if not isinstance(data, dict):
            continue
        for k, v in data.items():
            if ":" not in k or k.count(":") != 1:
                continue
            try:
                s, a = parse_verse_key(k)
            except ValueError:
                continue
            text = v if isinstance(v, str) else (v.get("text") or v.get("t") if isinstance(v, dict) else None)
            if not text:
                continue
            rows.append((stem, verse_id(s, a), text))
            if len(rows) >= 50_000:
                conn.executemany(
                    "INSERT OR REPLACE INTO transliteration_text (lang, verse_id, text) VALUES (?,?,?)",
                    rows,
                )
                rows.clear()
    if rows:
        conn.executemany(
            "INSERT OR REPLACE INTO transliteration_text (lang, verse_id, text) VALUES (?,?,?)",
            rows,
        )

    # Wave 3.2: populate translit_fts from the canonical "transliteration"
    # lang. Adds ~3-5 MB; queries become "/v3/search?type=translit&q=rahman".
    conn.execute(
        "INSERT INTO translit_fts (rowid, verse_id, text) "
        "SELECT verse_id, verse_id, text "
        "FROM transliteration_text WHERE lang = 'transliteration'"
    )
    conn.commit()


def _populate_surah_info(conn: sqlite3.Connection) -> None:
    base = DATA_ROOT / "surah-info"
    if not base.exists():
        return
    catalog = maybe_read_json("surah-info/index.json") or []
    for entry in catalog:
        lang = entry.get("lang")
        if isinstance(lang, str):
            conn.execute(
                "INSERT OR REPLACE INTO surah_info_langs (lang, name) VALUES (?, ?)",
                (lang, entry.get("name") or lang),
            )

    for fname in sorted(os.listdir(base)):
        if not fname.endswith(".json") or fname == "index.json":
            continue
        lang = fname[:-5]
        with open(base / fname, encoding="utf-8") as f:
            data = json.load(f)
        if not isinstance(data, dict):
            continue
        rows: list[tuple] = []
        for k, v in data.items():
            if not k.isdigit() or not isinstance(v, dict):
                continue
            rows.append((
                lang,
                int(k),
                v.get("surah_name"),
                v.get("text"),
                v.get("short_text"),
            ))
        if rows:
            conn.executemany(
                "INSERT OR REPLACE INTO surah_info (lang, surah_id, surah_name, text, short_text) VALUES (?,?,?,?,?)",
                rows,
            )
    conn.commit()


def _populate_themes(conn: sqlite3.Connection) -> None:
    data = maybe_read_json("ayah-themes/data.json")
    if not isinstance(data, list):
        return
    rows: list[tuple] = []
    for entry in data:
        if not isinstance(entry, dict):
            continue
        s = entry.get("surah_number")
        a_from = entry.get("ayah_from")
        a_to = entry.get("ayah_to") or a_from
        theme = entry.get("theme") or ""
        keywords = entry.get("keywords") or None
        if not isinstance(s, int) or not isinstance(a_from, int):
            continue
        for a in range(a_from, (a_to or a_from) + 1):
            rows.append((verse_id(s, a), theme, keywords))
    if rows:
        conn.executemany(
            "INSERT INTO ayah_themes (verse_id, theme, keywords) VALUES (?,?,?)",
            rows,
        )
    conn.commit()


def _populate_similar_ayahs(conn: sqlite3.Connection) -> None:
    data = maybe_read_json("similar-ayah/similar_ayah.json")
    if not isinstance(data, dict):
        return
    rows: list[tuple] = []
    for k, lst in data.items():
        if ":" not in k or not isinstance(lst, list):
            continue
        try:
            s, a = parse_verse_key(k)
        except ValueError:
            continue
        src = verse_id(s, a)
        for entry in lst:
            mk = entry.get("matched_ayah_key") if isinstance(entry, dict) else None
            if not mk:
                continue
            try:
                ms, ma = parse_verse_key(mk)
            except ValueError:
                continue
            tgt = verse_id(ms, ma)
            mw = entry.get("match_words")
            rows.append((
                src, tgt,
                entry.get("score"),
                entry.get("coverage"),
                entry.get("matched_words_count"),
                json.dumps(mw, ensure_ascii=False) if mw else None,
            ))
    if rows:
        conn.executemany(
            "INSERT OR REPLACE INTO similar_ayahs "
            "(verse_id, similar_verse_id, score, coverage, matched_count, match_words) "
            "VALUES (?,?,?,?,?,?)",
            rows,
        )
    conn.commit()


def _populate_mutashabihat(conn: sqlite3.Connection) -> None:
    base = DATA_ROOT / "mutashabihat"
    if not base.exists():
        return
    rows: list[tuple] = []
    for entry in sorted(base.iterdir()):
        if not entry.is_dir():
            continue
        phrases = entry / "phrases.json"
        if not phrases.exists():
            continue
        with open(phrases, encoding="utf-8") as f:
            data = json.load(f)
        if not isinstance(data, dict):
            continue
        for v in data.values():
            src = (v.get("source") or {}).get("key") if isinstance(v, dict) else None
            ayah = v.get("ayah") if isinstance(v, dict) else None
            if not src or not isinstance(ayah, dict):
                continue
            try:
                s, a = parse_verse_key(src)
            except ValueError:
                continue
            src_id = verse_id(s, a)
            for matched_key, positions in ayah.items():
                if matched_key == src or ":" not in matched_key:
                    continue
                try:
                    ms, ma = parse_verse_key(matched_key)
                except ValueError:
                    continue
                rows.append((
                    src_id, verse_id(ms, ma),
                    json.dumps(positions[0] if positions else None, ensure_ascii=False),
                ))
    if rows:
        conn.executemany(
            "INSERT OR REPLACE INTO mutashabihat (verse_id, matched_verse_id, match_positions) "
            "VALUES (?,?,?)",
            rows,
        )
    conn.commit()


def _populate_mushaf_layouts(conn: sqlite3.Connection) -> None:
    base = DATA_ROOT / "mushaf-layout"
    if not base.exists():
        return
    rows: list[tuple] = []
    for fname in sorted(os.listdir(base)):
        if not fname.endswith(".json"):
            continue
        layout_id = fname[:-5]
        with open(base / fname, encoding="utf-8") as f:
            data = json.load(f)
        if not isinstance(data, list):
            continue
        per_page: dict[int, int] = {}
        for entry in data:
            if not isinstance(entry, dict):
                continue
            p = entry.get("page_number")
            if not isinstance(p, int):
                continue
            per_page[p] = per_page.get(p, 0) + 1
            line_no = per_page[p]
            rows.append((
                layout_id, p, line_no,
                entry.get("line_type"),
                1 if entry.get("is_centered") else 0,
                entry.get("first_word_id"),
                entry.get("last_word_id"),
                entry.get("surah_number"),
            ))
    if rows:
        conn.executemany(
            "INSERT OR REPLACE INTO mushaf_layouts "
            "(layout_id, page, line_no, line_type, is_centered, first_word_id, last_word_id, surah_number) "
            "VALUES (?,?,?,?,?,?,?,?)",
            rows,
        )
    conn.commit()


def _populate_fonts(conn: sqlite3.Connection) -> None:
    catalog = maybe_read_json("fonts/catalog.json")
    if not isinstance(catalog, list):
        return
    rows = [
        (entry["id"], entry.get("detail_url"), json.dumps(entry.get("files") or [], ensure_ascii=False))
        for entry in catalog if isinstance(entry, dict) and "id" in entry
    ]
    if rows:
        conn.executemany(
            "INSERT INTO fonts (font_id, detail_url, files_json) VALUES (?,?,?)",
            rows,
        )
    conn.commit()


def _populate_topics(conn: sqlite3.Connection) -> None:
    data = maybe_read_json("topics/data.json")
    if not isinstance(data, dict):
        return
    topic_rows: list[tuple] = []
    verse_rows: list[tuple] = []
    for slug, entry in data.items():
        if not isinstance(entry, dict):
            continue
        topic_rows.append((slug, entry.get("name") or slug))
        for vk in entry.get("verse_keys", []) or []:
            if not isinstance(vk, str) or ":" not in vk:
                continue
            try:
                s, a = parse_verse_key(vk)
            except ValueError:
                continue
            verse_rows.append((slug, verse_id(s, a)))
    if topic_rows:
        conn.executemany("INSERT OR REPLACE INTO topics (slug, name) VALUES (?,?)", topic_rows)
    if verse_rows:
        conn.executemany(
            "INSERT OR REPLACE INTO topic_verses (topic_slug, verse_id) VALUES (?,?)",
            verse_rows,
        )
    conn.commit()


def build(out_dir: Path) -> Path:
    db_path = out_dir / "resources.db"
    print(f"[resources] building {db_path}")
    conn = open_db(db_path)
    try:
        with step("schema"):
            conn.executescript(SCHEMA)
        with step("transliterations"):
            _populate_transliteration(conn)
        with step("surah info"):
            _populate_surah_info(conn)
        with step("themes"):
            _populate_themes(conn)
        with step("similar ayahs"):
            _populate_similar_ayahs(conn)
        with step("mutashabihat"):
            _populate_mutashabihat(conn)
        with step("mushaf layouts"):
            _populate_mushaf_layouts(conn)
        with step("fonts catalog"):
            _populate_fonts(conn)
        with step("topics"):
            _populate_topics(conn)
    finally:
        with step("vacuum"):
            finalize_db(conn)
    print(f"[resources] {db_path.stat().st_size / 1024 / 1024:.1f} MB")
    return db_path

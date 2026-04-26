"""
translations.db — verse-level translations + word-by-word translations.

Verse text is stored as zstd-compressed BLOBs (level 19 with a small trained
dictionary). Footnotes are stored as compressed JSON blobs.

Inputs:
    data/translations/index.json
    data/translations/<id>.json              # {verse_key: {t, f?}} or {verse_key: {text, footnotes?}}
    data/words/translations/index.json
    data/words/translations/<lang>.json      # {word_key: text} or {word_key: {t}}

Output: dist/translations.db
"""
from __future__ import annotations

import json
import re
import sqlite3
from pathlib import Path

import zstandard as zstd

from .common import (
    DATA_ROOT,
    finalize_db,
    maybe_read_json,
    open_db,
    parse_verse_key,
    parse_word_key,
    read_json,
    step,
    verse_id,
)

SCHEMA = """
CREATE TABLE translations (
  translation_id INTEGER PRIMARY KEY,
  name           TEXT,
  language       TEXT,
  author         TEXT,
  direction      TEXT
);

-- text_zstd is zstd(level=19) with a per-translation trained dictionary
-- that lives in translation_dicts. footnotes_zstd is zstd(JSON) without dict.
CREATE TABLE translation_text (
  translation_id INTEGER NOT NULL,
  verse_id       INTEGER NOT NULL,
  text_zstd      BLOB NOT NULL,
  footnotes_zstd BLOB,
  PRIMARY KEY (translation_id, verse_id)
) WITHOUT ROWID;

CREATE TABLE translation_dicts (
  translation_id INTEGER PRIMARY KEY,
  dict_blob      BLOB NOT NULL
);

-- Word-by-word translations: lang stem keyed (catalog has integer ids too).
CREATE TABLE word_translation_langs (
  lang        TEXT PRIMARY KEY,
  id          INTEGER,
  name        TEXT,
  language    TEXT,
  direction   TEXT,
  word_count  INTEGER
);

CREATE TABLE word_translation_text (
  lang     TEXT NOT NULL,
  word_id  INTEGER NOT NULL,
  text     TEXT NOT NULL,            -- short ~5-30 chars, zstd not worth it
  PRIMARY KEY (lang, word_id)
) WITHOUT ROWID;
"""


_FNOTE_RE = re.compile(r"\d+")


def _coerce_text(raw: object) -> str:
    if isinstance(raw, str):
        return raw
    if isinstance(raw, list):
        # A handful of translators ship `t` as a list of paragraph strings.
        return "\n".join(x for x in raw if isinstance(x, str))
    return ""


def _normalize_translation_value(v: object) -> tuple[str, list[dict] | None]:
    if isinstance(v, str):
        return v, None
    if not isinstance(v, dict):
        return "", None
    text = _coerce_text(v.get("text") or v.get("t") or "")
    footnotes: list[dict] | None = None
    if "footnotes" in v and isinstance(v["footnotes"], list):
        footnotes = [x for x in v["footnotes"] if isinstance(x, dict)]
    elif "f" in v and isinstance(v["f"], dict):
        footnotes = [
            {"id": int(k) if str(k).isdigit() else k, "text": ft}
            for k, ft in v["f"].items()
        ]
    if footnotes == []:
        footnotes = None
    return text, footnotes


def _build_word_id_lookup(core_db_path: Path) -> dict[int, int]:
    """(verse_id * 1000 + position) → word_id, mirroring core.db's encoding."""
    conn = sqlite3.connect(f"file:{core_db_path}?mode=ro", uri=True)
    out: dict[int, int] = {}
    for wid, vid, pos in conn.execute("SELECT word_id, verse_id, position FROM words"):
        out[vid * 1000 + pos] = wid
    conn.close()
    return out


def _populate_translation_catalog(conn: sqlite3.Connection) -> list[int]:
    catalog = read_json("translations/index.json")
    rows = []
    ids: list[int] = []
    for entry in catalog:
        tid = entry.get("id")
        if not isinstance(tid, int):
            continue
        ids.append(tid)
        rows.append((
            tid,
            entry.get("name"),
            entry.get("language"),
            entry.get("author"),
            entry.get("direction"),
        ))
    conn.executemany(
        "INSERT INTO translations (translation_id, name, language, author, direction) VALUES (?,?,?,?,?)",
        rows,
    )
    conn.commit()
    return ids


def _populate_translation_text(conn: sqlite3.Connection, ids: list[int]) -> None:
    """
    For each translation:
      1. Train a zstd dict (~16 KB) on a sample of its verses.
      2. Compress every verse with that dict at level 19.
    Result: ~3-4× smaller than raw JSON for verbose translators.
    """
    rows: list[tuple] = []
    for tid in ids:
        path = DATA_ROOT / "translations" / f"{tid}.json"
        if not path.exists():
            continue
        with open(path, encoding="utf-8") as f:
            data = json.load(f)
        if not isinstance(data, dict):
            continue

        # Collect (verse_id, text, footnotes_json) tuples for this translation.
        # Sort key iteration explicitly so dict-training samples + insert order
        # are deterministic regardless of upstream JSON parser quirks.
        items: list[tuple[int, str, str | None]] = []
        samples: list[bytes] = []
        for k in sorted(data.keys()):
            v = data[k]
            if ":" not in k:
                continue
            try:
                s, a = parse_verse_key(k)
            except ValueError:
                continue
            text, footnotes = _normalize_translation_value(v)
            if not text:
                continue
            footnotes_str = json.dumps(footnotes, ensure_ascii=False, sort_keys=True) if footnotes else None
            items.append((verse_id(s, a), text, footnotes_str))
            if len(samples) < 500:
                samples.append(text.encode("utf-8"))
        if not items:
            continue
        # Sort items by verse_id so SQLite page layout is reproducible too.
        items.sort(key=lambda x: x[0])

        # Train a per-translation dict (skip on tiny corpora — zstd needs >= ~7 samples).
        dict_data: zstd.ZstdCompressionDict | None = None
        try:
            if len(samples) >= 7:
                dict_data = zstd.train_dictionary(16 * 1024, samples, level=19)
                conn.execute(
                    "INSERT OR REPLACE INTO translation_dicts (translation_id, dict_blob) VALUES (?, ?)",
                    (tid, dict_data.as_bytes()),
                )
        except zstd.ZstdError:
            dict_data = None

        cctx = zstd.ZstdCompressor(level=19, dict_data=dict_data) if dict_data else zstd.ZstdCompressor(level=19)
        cctx_fnotes = zstd.ZstdCompressor(level=15)

        for vid, text, footnotes_str in items:
            text_blob = cctx.compress(text.encode("utf-8"))
            fnotes_blob = cctx_fnotes.compress(footnotes_str.encode("utf-8")) if footnotes_str else None
            rows.append((tid, vid, text_blob, fnotes_blob))
            if len(rows) >= 25_000:
                conn.executemany(
                    "INSERT OR REPLACE INTO translation_text (translation_id, verse_id, text_zstd, footnotes_zstd) "
                    "VALUES (?,?,?,?)",
                    rows,
                )
                rows.clear()
    if rows:
        conn.executemany(
            "INSERT OR REPLACE INTO translation_text (translation_id, verse_id, text_zstd, footnotes_zstd) "
            "VALUES (?,?,?,?)",
            rows,
        )
    conn.commit()


_LANG_SAFE_RE = re.compile(r"[^a-z0-9_]")


def _word_tl_table(lang: str) -> str:
    """Sanitize a lang code into a SQLite-safe identifier suffix.

    `english_transliterationrtf_updated` → `word_tl_english_transliterationrtf_updated`
    `tr.tr` → `word_tl_tr_tr`
    """
    safe = _LANG_SAFE_RE.sub("_", lang.lower())
    return f"word_tl_{safe}"


def _populate_word_translations(conn: sqlite3.Connection, core_db_path: Path) -> None:
    catalog = maybe_read_json("words/translations/index.json")
    if not isinstance(catalog, list):
        return

    # Build index lookups
    word_id_lookup = _build_word_id_lookup(core_db_path)

    cat_rows = []
    for entry in catalog:
        lang = entry.get("lang")
        if not isinstance(lang, str):
            continue
        cat_rows.append((
            lang,
            entry.get("id"),
            entry.get("name"),
            entry.get("language"),
            entry.get("direction"),
            entry.get("word_count"),
        ))
    conn.executemany(
        "INSERT OR REPLACE INTO word_translation_langs (lang, id, name, language, direction, word_count) "
        "VALUES (?,?,?,?,?,?)",
        cat_rows,
    )

    # Wave 3.3: write per-language tables `word_tl_<lang>` instead of one
    # wide (lang, word_id, text) table. Drops the (lang) discriminator
    # index overhead and lets each per-lang query touch a single small
    # B-tree (one per lang in mmap'd page cache, not all 44).
    #
    # The legacy `word_translation_text` table is no longer populated;
    # the Go side falls back to it only on pre-3.3 corpora.
    for entry in catalog:
        lang = entry.get("lang")
        if not isinstance(lang, str):
            continue
        path = DATA_ROOT / "words" / "translations" / f"{lang}.json"
        if not path.exists():
            continue
        table = _word_tl_table(lang)
        conn.execute(
            f"CREATE TABLE IF NOT EXISTS {table} ("
            f"  word_id INTEGER PRIMARY KEY, "
            f"  text    TEXT NOT NULL"
            f") WITHOUT ROWID"
        )
        with open(path, encoding="utf-8") as f:
            data = json.load(f)
        if not isinstance(data, dict):
            continue
        rows = []
        for k in sorted(data.keys()):
            v = data[k]
            if k.count(":") != 2:
                continue
            try:
                s, a, w = parse_word_key(k)
            except ValueError:
                continue
            wid = word_id_lookup.get(verse_id(s, a) * 1000 + w)
            if wid is None:
                continue
            text = v if isinstance(v, str) else (v.get("t") or v.get("text") if isinstance(v, dict) else None)
            if not text:
                continue
            rows.append((wid, text))
            if len(rows) >= 50_000:
                conn.executemany(
                    f"INSERT OR REPLACE INTO {table} (word_id, text) VALUES (?,?)",
                    rows,
                )
                rows.clear()
        if rows:
            conn.executemany(
                f"INSERT OR REPLACE INTO {table} (word_id, text) VALUES (?,?)",
                rows,
            )
    conn.commit()


def build(out_dir: Path) -> Path:
    db_path = out_dir / "translations.db"
    core_db = out_dir / "core.db"
    print(f"[translations] building {db_path}")
    if not core_db.exists():
        raise SystemExit("translations.db requires core.db; build core first.")

    conn = open_db(db_path)
    try:
        with step("schema"):
            conn.executescript(SCHEMA)
        with step("translation catalog"):
            ids = _populate_translation_catalog(conn)
        with step(f"translation text ({len(ids)} translations)"):
            _populate_translation_text(conn, ids)
        with step("word translations"):
            _populate_word_translations(conn, core_db)
    finally:
        with step("vacuum"):
            finalize_db(conn)
    print(f"[translations] {db_path.stat().st_size / 1024 / 1024:.1f} MB")
    return db_path

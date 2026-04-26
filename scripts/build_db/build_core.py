"""
core.db — verse meta, words, multi-script verse text, morphology, FTS.

Inputs:
    data/metadata/{ayah,juz,hizb,rub,ruku,manzil,sajda,surah_names}.json
    data/quran/<id>-raw.json     (word- and verse-level scripts from QUL)
    data/morphology/enriched_data.json
    data/mushaf-layout/kfgqpc_v4_layout_1441h_print.json

Output: dist/core.db
"""
from __future__ import annotations

import sqlite3
import unicodedata
from collections import defaultdict
from pathlib import Path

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


# ---------------------------------------------------------------------------
# QUL "raw" file ID → script name + level (word | verse).
# Keep aligned with src/core/quran-script-from-raw.ts.
# ---------------------------------------------------------------------------
WORD_SCRIPT_FILES: dict[str, str] = {
    # script -> filename stem (one of several IDs that produce the same script)
    "uthmani":  "47",
    "indopak":  "48",
    "tajweed":  "49",
    "qpc_hafs": "565",
    "simple":   "61",
}
VERSE_SCRIPT_FILES: dict[str, str] = {
    # verse-level texts (one row per ayah, not per word)
    "uthmani":  "80",
    "indopak":  "81",
    "tajweed":  "85",
    "qpc_hafs": "566",
    "simple":   "82",
}

SAJDA_ENUM = {"required": 1, "obligatory": 1, "recommended": 2, "optional": 2}
TYPE_ENUM = {"word": 1, "end": 2, "pause": 3}  # word.type column


SCHEMA = """
CREATE TABLE verses (
  verse_id      INTEGER PRIMARY KEY,
  surah         INTEGER NOT NULL,
  ayah          INTEGER NOT NULL,
  page          INTEGER NOT NULL DEFAULT 1,
  juz           INTEGER NOT NULL DEFAULT 1,
  hizb          INTEGER NOT NULL DEFAULT 1,
  rub_el_hizb   INTEGER,
  ruku          INTEGER NOT NULL DEFAULT 1,
  manzil        INTEGER NOT NULL DEFAULT 1,
  words_count   INTEGER NOT NULL DEFAULT 0,
  sajdah        INTEGER
);
CREATE INDEX verses_by_page  ON verses(page);
CREATE INDEX verses_by_juz   ON verses(juz);
CREATE INDEX verses_by_hizb  ON verses(hizb);
CREATE INDEX verses_by_ruku  ON verses(ruku);
CREATE INDEX verses_by_surah ON verses(surah);

CREATE TABLE verse_text (
  verse_id  INTEGER PRIMARY KEY REFERENCES verses(verse_id),
  uthmani   TEXT,
  simple    TEXT,
  indopak   TEXT,
  tajweed   TEXT,
  qpc_hafs  TEXT
);

CREATE TABLE words (
  word_id    INTEGER PRIMARY KEY,
  verse_id   INTEGER NOT NULL REFERENCES verses(verse_id),
  position   INTEGER NOT NULL,
  page       INTEGER,
  line       INTEGER,
  type       INTEGER,
  uthmani    TEXT,
  indopak    TEXT,
  simple     TEXT,
  tajweed    TEXT,
  qpc_hafs   TEXT,
  code_v1    TEXT,
  code_v2    TEXT,
  pause_mark TEXT
);
CREATE INDEX words_by_verse ON words(verse_id, position);
-- Wave 3.7: makes GET /v3/mushaf/page/{n} an O(log n) seek instead of
-- a fallback scan via the verses table.
CREATE INDEX words_by_page ON words(page, line, position);

CREATE TABLE word_segments (
  word_id      INTEGER NOT NULL REFERENCES words(word_id),
  seg_index    INTEGER NOT NULL,
  form         TEXT,
  pos          TEXT,
  segment_type TEXT,
  root         TEXT,
  lemma        TEXT,
  gender       TEXT,
  "number"     TEXT,
  "case"       TEXT,
  state        TEXT,
  aspect       TEXT,
  voice        TEXT,
  mood         TEXT,
  person       TEXT,
  verb_form    TEXT,
  syntax_role  TEXT,
  declinability TEXT,
  case_mood    TEXT,
  gloss        TEXT,
  PRIMARY KEY (word_id, seg_index)
);
CREATE INDEX word_seg_by_root  ON word_segments(root)  WHERE root  IS NOT NULL;
CREATE INDEX word_seg_by_lemma ON word_segments(lemma) WHERE lemma IS NOT NULL;

CREATE TABLE surahs (
  surah_id         INTEGER PRIMARY KEY,
  name_arabic      TEXT NOT NULL,
  name_simple      TEXT NOT NULL,
  name_complex     TEXT,
  revelation_place TEXT,
  revelation_order INTEGER,
  verses_count     INTEGER NOT NULL,
  bismillah_pre    INTEGER NOT NULL DEFAULT 0,
  first_page       INTEGER,
  last_page        INTEGER
);

-- Versioned key/value bag (corpus_version, build_time, etc.)
CREATE TABLE meta (
  k TEXT PRIMARY KEY,
  v TEXT
);

-- Full-text search over Arabic forms + lemma/root/gloss.
CREATE VIRTUAL TABLE words_fts USING fts5(
  uthmani UNINDEXED,    -- preserved verbatim, but tokenized below
  uthmani_search,
  root,
  lemma,
  gloss,
  content='',
  tokenize='unicode61 remove_diacritics 2'
);

-- Wave 3.2: English-aware FTS over morphology gloss. Porter stemming
-- ('mercy' matches 'merciful'), diacritic-folded. word_id stored as
-- rowid + UNINDEXED column for retrieval.
CREATE VIRTUAL TABLE gloss_fts USING fts5(
  gloss,
  word_id UNINDEXED,
  content='',
  tokenize='porter unicode61 remove_diacritics 2'
);
"""


def _load_metadata_buckets() -> dict[str, dict]:
    return {
        "juz":    read_json("metadata/juz.json"),
        "hizb":   read_json("metadata/hizb.json"),
        "rub":    read_json("metadata/rub.json"),
        "ruku":   read_json("metadata/ruku.json"),
        "manzil": read_json("metadata/manzil.json"),
    }


def _expand_ranges(spec: str, surah: int) -> list[tuple[int, int]]:
    out: list[tuple[int, int]] = []
    for part in spec.split(","):
        part = part.strip()
        if not part:
            continue
        if "-" in part:
            lo_s, hi_s = part.split("-", 1)
            lo, hi = int(lo_s.strip()), int(hi_s.strip())
            for ay in range(lo, hi + 1):
                out.append((surah, ay))
        else:
            out.append((surah, int(part)))
    return out


def _apply_bucket(bucket: dict, key: str) -> dict[int, int]:
    """Map verse_id → bucket number for a metadata bucket."""
    out: dict[int, int] = {}
    for row in bucket.values():
        n = row.get(key)
        mapping = row.get("verse_mapping")
        if n is None or not mapping:
            continue
        for sk, ranges in mapping.items():
            surah = int(sk)
            for s, a in _expand_ranges(ranges, surah):
                out[verse_id(s, a)] = n
    return out


def _build_word_to_page() -> dict[int, int]:
    layout = maybe_read_json(
        "mushaf-layout/kfgqpc_v4_layout_1441h_print.json"
    )
    if not layout:
        return {}
    out: dict[int, int] = {}
    for line in layout:
        if line.get("line_type") != "ayah":
            continue
        lo = line.get("first_word_id")
        hi = line.get("last_word_id")
        page = line.get("page_number")
        if not isinstance(lo, int) or not isinstance(hi, int) or not isinstance(page, int):
            continue
        for wid in range(lo, hi + 1):
            out[wid] = page
    return out


def _build_word_to_line() -> dict[int, int]:
    layout = maybe_read_json(
        "mushaf-layout/kfgqpc_v4_layout_1441h_print.json"
    )
    if not layout:
        return {}
    out: dict[int, int] = {}
    line_no_per_page: dict[int, int] = defaultdict(int)
    for entry in layout:
        page = entry.get("page_number")
        if not isinstance(page, int):
            continue
        line_no_per_page[page] += 1
        line_no = line_no_per_page[page]
        if entry.get("line_type") != "ayah":
            continue
        lo, hi = entry.get("first_word_id"), entry.get("last_word_id")
        if not isinstance(lo, int) or not isinstance(hi, int):
            continue
        for wid in range(lo, hi + 1):
            out[wid] = line_no
    return out


def _populate_verses(conn: sqlite3.Connection) -> dict[str, int]:
    """Insert one row per verse + return verse_key → verse_id map."""
    ayah_meta = read_json("metadata/ayah.json")
    juz    = _apply_bucket(read_json("metadata/juz.json"),    "juz_number")
    hizb   = _apply_bucket(read_json("metadata/hizb.json"),   "hizb_number")
    rub    = _apply_bucket(read_json("metadata/rub.json"),    "rub_number")
    ruku   = _apply_bucket(read_json("metadata/ruku.json"),   "ruku_number")
    manzil = _apply_bucket(read_json("metadata/manzil.json"), "manzil_number")
    sajda  = read_json("metadata/sajda.json")

    sajda_by_id: dict[int, int] = {}
    for row in sajda.values():
        vk = row.get("verse_key")
        if not vk:
            continue
        s, a = parse_verse_key(vk)
        kind = (row.get("sajda_type") or "").lower()
        sajda_by_id[verse_id(s, a)] = SAJDA_ENUM.get(kind, 0)

    # word→page from mushaf layout, joined via the QUL raw word index.
    word_to_page = _build_word_to_page()
    raw_words = None
    for fid in ("47", "48", "52", "565"):
        raw_words = maybe_read_json(f"quran/{fid}-raw.json")
        if raw_words:
            break

    first_word_id_per_verse: dict[int, int] = {}
    if raw_words:
        for w in raw_words.values():
            sur = w.get("surah")
            ay = w.get("ayah")
            wid = w.get("id")
            if sur is None or ay is None or not isinstance(wid, int):
                continue
            vid = verse_id(int(sur), int(ay))
            cur = first_word_id_per_verse.get(vid)
            if cur is None or wid < cur:
                first_word_id_per_verse[vid] = wid

    rows: list[tuple] = []
    keys_to_id: dict[str, int] = {}
    for row in ayah_meta.values():
        vk = row.get("verse_key")
        if not vk:
            continue
        s, a = parse_verse_key(vk)
        vid = verse_id(s, a)
        keys_to_id[vk] = vid
        wc = row.get("words_count") or 0
        page = 1
        fw = first_word_id_per_verse.get(vid)
        if fw is not None:
            page = word_to_page.get(fw, 1)
        rows.append((
            vid, s, a, page,
            juz.get(vid, 1), hizb.get(vid, 1), rub.get(vid),
            ruku.get(vid, 1), manzil.get(vid, 1), wc,
            sajda_by_id.get(vid) or None,
        ))

    conn.executemany(
        "INSERT INTO verses (verse_id, surah, ayah, page, juz, hizb, rub_el_hizb, ruku, manzil, words_count, sajdah) "
        "VALUES (?,?,?,?,?,?,?,?,?,?,?)",
        rows,
    )
    conn.commit()
    return keys_to_id


def _populate_verse_text(conn: sqlite3.Connection) -> None:
    by_vid: dict[int, dict[str, str]] = defaultdict(dict)

    # Verse-level scripts: {verse_key: text} or {verse_key: {text}}
    for script, fid in VERSE_SCRIPT_FILES.items():
        data = maybe_read_json(f"quran/{fid}-raw.json")
        if not data:
            continue
        for k, v in data.items():
            if ":" not in k:
                continue
            try:
                s, a = parse_verse_key(k)
            except ValueError:
                continue
            vid = verse_id(s, a)
            text = v if isinstance(v, str) else (v.get("text") or v.get("t") if isinstance(v, dict) else None)
            if text is not None:
                by_vid[vid][script] = text

    # Word-level scripts: assemble verse text by joining word texts in order.
    for script, fid in WORD_SCRIPT_FILES.items():
        data = maybe_read_json(f"quran/{fid}-raw.json")
        if not data:
            continue
        words_by_verse: dict[int, list[tuple[int, str]]] = defaultdict(list)
        for v in data.values():
            sur = v.get("surah")
            ay = v.get("ayah")
            w = v.get("word")
            text = v.get("text")
            if sur is None or ay is None or w is None or text is None:
                continue
            vid = verse_id(int(sur), int(ay))
            words_by_verse[vid].append((int(w), text))
        for vid, items in words_by_verse.items():
            items.sort(key=lambda x: x[0])
            joined = " ".join(t for _, t in items)
            # Don't override if a verse-level script already provided it.
            by_vid[vid].setdefault(script, joined)

    rows = [
        (vid, d.get("uthmani"), d.get("simple"), d.get("indopak"), d.get("tajweed"), d.get("qpc_hafs"))
        for vid, d in by_vid.items()
    ]
    conn.executemany(
        "INSERT INTO verse_text (verse_id, uthmani, simple, indopak, tajweed, qpc_hafs) VALUES (?,?,?,?,?,?)",
        rows,
    )
    conn.commit()


def _populate_words(conn: sqlite3.Connection) -> None:
    word_to_page = _build_word_to_page()
    word_to_line = _build_word_to_line()

    # Aggregate word rows from all per-script files (one row per word_id, columns per script).
    by_id: dict[int, dict] = {}

    def merge_script(file_id: str, script_col: str) -> None:
        data = maybe_read_json(f"quran/{file_id}-raw.json")
        if not data:
            return
        for entry in data.values():
            wid = entry.get("id")
            if not isinstance(wid, int):
                continue
            row = by_id.setdefault(wid, {})
            row.setdefault("surah", int(entry["surah"]))
            row.setdefault("ayah", int(entry["ayah"]))
            row.setdefault("position", int(entry["word"]))
            text = entry.get("text")
            if text is not None:
                row[script_col] = text

    for script, fid in WORD_SCRIPT_FILES.items():
        merge_script(fid, script)

    rows = []
    for wid, row in by_id.items():
        s, a = row["surah"], row["ayah"]
        rows.append((
            wid,
            verse_id(s, a),
            row["position"],
            word_to_page.get(wid),
            word_to_line.get(wid),
            None,                       # type — TODO: derive from QUL if available
            row.get("uthmani"),
            row.get("indopak"),
            row.get("simple"),
            row.get("tajweed"),
            row.get("qpc_hafs"),
            None, None, None,           # code_v1, code_v2, pause_mark — populated when files are present
        ))

    conn.executemany(
        "INSERT INTO words (word_id, verse_id, position, page, line, type, "
        "uthmani, indopak, simple, tajweed, qpc_hafs, code_v1, code_v2, pause_mark) "
        "VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        rows,
    )
    conn.commit()


def _populate_morphology(conn: sqlite3.Connection) -> None:
    rows = maybe_read_json("morphology/enriched_data.json")
    if not isinstance(rows, list):
        return

    # Group sub-word segments by word key (1:1:1) → ordered list.
    # The trailing segment number from `id` is *not* unique across the corpus
    # (~420 duplicate ids exist for genuinely distinct segments), so we keep
    # the source order and reassign seg_index sequentially per word below.
    grouped: dict[tuple[int, int, int], list[tuple[int, dict]]] = defaultdict(list)
    for r in rows:
        rid = r.get("id")
        if not rid:
            continue
        parts = rid.split(":")
        if len(parts) != 4:
            continue
        try:
            s, a, w, seg = (int(x) for x in parts)
        except ValueError:
            continue
        grouped[(s, a, w)].append((seg, r))

    # Build word_id lookup keyed by (verse_id, position) packed into one integer.
    # Word position can exceed 99 (Al-Baqara verse 282 has 129 words), so we
    # pad the position by 1000.
    cur = conn.execute("SELECT verse_id * 1000 + position AS k, word_id FROM words")
    word_id_lookup: dict[int, int] = {}
    for k, wid in cur:
        word_id_lookup[k] = wid

    db_rows = []
    for (s, a, w), segs in grouped.items():
        key = verse_id(s, a) * 1000 + w
        wid = word_id_lookup.get(key)
        if wid is None:
            continue
        # Stable order by source-id segment number; ties preserved (Python sort is stable).
        segs.sort(key=lambda x: x[0])
        for seg_idx, (_, r) in enumerate(segs, start=1):
            morph = r.get("morphology") or {}
            syntax = r.get("syntax") or {}
            db_rows.append((
                wid, seg_idx,
                r.get("form"),
                morph.get("pos"),
                morph.get("segment_type"),
                morph.get("root"),
                morph.get("lemma"),
                morph.get("gender"),
                morph.get("number"),
                morph.get("case"),
                morph.get("state"),
                morph.get("aspect"),
                morph.get("voice"),
                morph.get("mood"),
                morph.get("person"),
                morph.get("verb_form"),
                syntax.get("role_ar"),
                syntax.get("declinability"),
                syntax.get("case_mood"),
                syntax.get("gloss"),
            ))

    conn.executemany(
        'INSERT INTO word_segments (word_id, seg_index, form, pos, segment_type, root, lemma, '
        'gender, "number", "case", state, aspect, voice, mood, person, verb_form, '
        'syntax_role, declinability, case_mood, gloss) '
        'VALUES (' + ",".join(["?"] * 20) + ")",
        db_rows,
    )
    conn.commit()


# Arabic combining marks (harakat) — categorize as Mn during NFKD.
def _normalize_arabic(s: str) -> str:
    """
    Return a base-letter Arabic form: NFKD-decompose presentation forms (the
    Uthmani column stores font ligatures from U+FB50–U+FEFF, not real letters)
    and then drop combining marks. The result is what FTS5 unicode61 will see
    when a user types `الرحمن` — letters only, no diacritics, no ligatures.
    """
    if not s:
        return ""
    decomposed = unicodedata.normalize("NFKD", s)
    return "".join(c for c in decomposed if unicodedata.category(c) != "Mn")


def _populate_fts(conn: sqlite3.Connection) -> None:
    """Populate FTS over (uthmani, uthmani_search, root, lemma, gloss).

    `uthmani_search` is what the unicode61 tokenizer indexes. We populate it
    with a normalised form derived from `qpc_hafs` (real Arabic letters, with
    diacritics decomposed and stripped). The original `uthmani` column —
    which on the QUL corpus stores presentation-form ligatures (U+FCxx) —
    is kept UNINDEXED for verbatim retrieval only.
    """
    cur = conn.execute(
        """
        SELECT w.word_id, w.uthmani, w.qpc_hafs, w.indopak, w.simple,
               GROUP_CONCAT(DISTINCT s.root)  AS roots,
               GROUP_CONCAT(DISTINCT s.lemma) AS lemmas,
               GROUP_CONCAT(DISTINCT s.gloss) AS glosses
        FROM words w
        LEFT JOIN word_segments s ON s.word_id = w.word_id
        GROUP BY w.word_id
        """
    )
    fts_rows = []
    for wid, uthmani, qpc_hafs, indopak, simple, roots, lemmas, glosses in cur:
        # Pick the best base-letter source. qpc_hafs has the most complete
        # diacritized Arabic; indopak is a fallback. After normalisation we
        # also dedupe so a query for `رحمن` matches.
        searchable = _normalize_arabic(qpc_hafs or indopak or simple or uthmani or "")
        fts_rows.append((
            wid,
            uthmani or "",
            searchable,
            _normalize_arabic(roots or ""),
            _normalize_arabic(lemmas or ""),
            glosses or "",
        ))
    conn.executemany(
        "INSERT INTO words_fts (rowid, uthmani, uthmani_search, root, lemma, gloss) "
        "VALUES (?, ?, ?, ?, ?, ?)",
        fts_rows,
    )

    # Wave 3.2: separate gloss FTS with porter stemming for English-side
    # queries ("/search?type=gloss&q=mercy" matches "merciful", "mercifully",
    # etc.). One row per word_id, only when the gloss column is non-empty.
    gloss_rows = [
        (wid, gloss)
        for (wid, _u, _s, _r, _l, gloss) in fts_rows
        if gloss
    ]
    conn.executemany(
        "INSERT INTO gloss_fts (rowid, word_id, gloss) VALUES (?, ?, ?)",
        gloss_rows,
    )
    conn.commit()


def _populate_surahs(conn: sqlite3.Connection) -> None:
    src = read_json("metadata/surah_names.json")
    rows = []
    for sid_str, info in src.items():
        sid = int(sid_str)
        rows.append((
            sid,
            info.get("name_arabic", ""),
            info.get("name_simple", ""),
            info.get("name", info.get("name_simple", "")),
            (info.get("revelation_place") or "").lower() or None,
            info.get("revelation_order"),
            info.get("verses_count", 0),
            1 if info.get("bismillah_pre") else 0,
            None, None,
        ))
    conn.executemany(
        "INSERT INTO surahs (surah_id, name_arabic, name_simple, name_complex, "
        "revelation_place, revelation_order, verses_count, bismillah_pre, first_page, last_page) "
        "VALUES (?,?,?,?,?,?,?,?,?,?)",
        rows,
    )

    # Compute first/last page per surah from the verses table.
    conn.execute(
        """
        UPDATE surahs SET
          first_page = (SELECT MIN(v.page) FROM verses v WHERE v.surah = surahs.surah_id),
          last_page  = (SELECT MAX(v.page) FROM verses v WHERE v.surah = surahs.surah_id)
        """
    )
    conn.commit()


def build(out_dir: Path) -> Path:
    db_path = out_dir / "core.db"
    print(f"[core] building {db_path}")
    conn = open_db(db_path)
    try:
        with step("schema"):
            conn.executescript(SCHEMA)
        with step("verses + structural meta"):
            _populate_verses(conn)
        with step("verse_text (5 scripts)"):
            _populate_verse_text(conn)
        with step("words"):
            _populate_words(conn)
        with step("word_segments (morphology)"):
            _populate_morphology(conn)
        with step("words_fts (FTS5 index)"):
            _populate_fts(conn)
        with step("surahs"):
            _populate_surahs(conn)
        import time
        conn.execute("INSERT INTO meta (k, v) VALUES (?, ?), (?, ?)",
                     ("corpus_version", time.strftime("%Y.%m.%d"),
                      "built_at", time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())))
        conn.commit()
    finally:
        with step("vacuum + analyze"):
            finalize_db(conn)
    print(f"[core] {db_path.stat().st_size / 1024 / 1024:.1f} MB")
    return db_path

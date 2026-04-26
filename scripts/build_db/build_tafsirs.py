"""
tafsirs.db — per-tafsir, per-verse HTML compressed with zstd.

Inputs:
    data/tafsirs/index.json
    data/tafsirs/<id>/raw.json   ({verse_key: {text}})

Output: dist/tafsirs.db
"""
from __future__ import annotations

import json
import sqlite3
from pathlib import Path

import zstandard as zstd

from .common import (
    DATA_ROOT,
    finalize_db,
    open_db,
    parse_verse_key,
    read_json,
    sanitize_html,
    step,
    verse_id,
)

SCHEMA = """
CREATE TABLE tafsirs (
  tafsir_id  INTEGER PRIMARY KEY,
  name       TEXT,
  language   TEXT,
  author     TEXT,
  type       TEXT
);

-- html_zstd is zstd(level=9) with a per-tafsir trained dictionary that
-- lives in tafsir_dicts. Tafsirs without a trained dict fall back to
-- plain zstd(level=15) (controlled at write time below).
CREATE TABLE tafsir_text (
  tafsir_id  INTEGER NOT NULL,
  verse_id   INTEGER NOT NULL,
  group_from INTEGER,
  group_to   INTEGER,
  html_zstd  BLOB NOT NULL,
  PRIMARY KEY (tafsir_id, verse_id)
) WITHOUT ROWID;

CREATE TABLE tafsir_dicts (
  tafsir_id  INTEGER PRIMARY KEY,
  dict_blob  BLOB NOT NULL
);

CREATE TABLE meta (
  k TEXT PRIMARY KEY,
  v TEXT
);
"""


def _populate_catalog(conn: sqlite3.Connection) -> list[int]:
    catalog = read_json("tafsirs/index.json")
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
            entry.get("type"),
        ))
    conn.executemany(
        "INSERT INTO tafsirs (tafsir_id, name, language, author, type) VALUES (?,?,?,?,?)",
        rows,
    )
    conn.commit()
    return ids


def _populate_text(conn: sqlite3.Connection, ids: list[int]) -> None:
    """
    For each tafsir:
      1. Train a 32 KB zstd dict on a sample of its verses.
      2. Compress every verse with that dict at level 9 (gains plateau
         once a trained dict is present; level 15+ no-dict was ~2x ratio,
         level 9 + dict typically lands at 3-5x for HTML).
    Tafsirs with too few samples (<7) fall back to dict-less level 15.
    """
    rows: list[tuple] = []
    n_files = 0
    n_dicts = 0
    for tid in ids:
        path = DATA_ROOT / "tafsirs" / str(tid) / "raw.json"
        if not path.exists():
            continue
        n_files += 1
        with open(path, encoding="utf-8") as f:
            data = json.load(f)
        if not isinstance(data, dict):
            continue

        # Collect (verse_id, html) tuples; reservoir-sample for dict training.
        # Wave 3.9: sort key iteration so dict-training input is deterministic.
        items: list[tuple[int, str]] = []
        samples: list[bytes] = []
        for k in sorted(data.keys()):
            v = data[k]
            if ":" not in k:
                continue
            try:
                s, a = parse_verse_key(k)
            except ValueError:
                continue
            text = v.get("text") if isinstance(v, dict) else (v if isinstance(v, str) else None)
            if not text:
                continue
            text = sanitize_html(text)  # Wave 2.9 — once, at build time.
            items.append((verse_id(s, a), text))
            if len(samples) < 500:
                samples.append(text.encode("utf-8"))
        if not items:
            continue
        items.sort(key=lambda x: x[0])  # stable insert order → reproducible page layout

        # Train per-tafsir dict (skip on tiny corpora — zstd needs ≥7 samples).
        dict_data: zstd.ZstdCompressionDict | None = None
        try:
            if len(samples) >= 7:
                dict_data = zstd.train_dictionary(32 * 1024, samples, level=9)
                conn.execute(
                    "INSERT OR REPLACE INTO tafsir_dicts (tafsir_id, dict_blob) VALUES (?, ?)",
                    (tid, dict_data.as_bytes()),
                )
                n_dicts += 1
        except zstd.ZstdError:
            dict_data = None

        cctx = (
            zstd.ZstdCompressor(level=9, dict_data=dict_data)
            if dict_data
            else zstd.ZstdCompressor(level=15)
        )

        for vid, text in items:
            blob = cctx.compress(text.encode("utf-8"))
            rows.append((tid, vid, None, None, blob))
            if len(rows) >= 5_000:
                conn.executemany(
                    "INSERT OR REPLACE INTO tafsir_text (tafsir_id, verse_id, group_from, group_to, html_zstd) "
                    "VALUES (?,?,?,?,?)",
                    rows,
                )
                rows.clear()
    if rows:
        conn.executemany(
            "INSERT OR REPLACE INTO tafsir_text (tafsir_id, verse_id, group_from, group_to, html_zstd) "
            "VALUES (?,?,?,?,?)",
            rows,
        )
    conn.commit()
    print(f"    ingested {n_files} tafsir files ({n_dicts} with trained dicts)", end="")


def build(out_dir: Path) -> Path:
    db_path = out_dir / "tafsirs.db"
    print(f"[tafsirs] building {db_path}")
    conn = open_db(db_path)
    try:
        with step("schema"):
            conn.executescript(SCHEMA)
        with step("catalog"):
            ids = _populate_catalog(conn)
        with step(f"text (zstd, level 18, {len(ids)} tafsirs)"):
            _populate_text(conn, ids)
    finally:
        with step("vacuum"):
            finalize_db(conn)
    print(f"[tafsirs] {db_path.stat().st_size / 1024 / 1024:.1f} MB")
    return db_path

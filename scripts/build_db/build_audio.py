"""
audio.db — recitations catalog + per-ayah segment data.

Inputs:
    data/audio/recitations.json
    data/recitations/<id>/ayah-recitation-*.json   (per-ayah, with segments)
    data/recitations/<id>/surah.json               (per-surah)
    data/recitations/<id>/segments.json            (separate segment dump, when present)

Output: dist/audio.db
"""
from __future__ import annotations

import json
import os
import re
import struct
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
CREATE TABLE recitations (
  recitation_id  INTEGER PRIMARY KEY,
  reciter        TEXT,
  name           TEXT,
  style          TEXT,
  audio_format   TEXT,
  url_template   TEXT,
  segments_count INTEGER NOT NULL DEFAULT 0,
  files_count    INTEGER,
  relative_path  TEXT
);

CREATE TABLE recitation_audio (
  recitation_id INTEGER NOT NULL,
  verse_id      INTEGER NOT NULL,        -- 0 for surah-only entries (uses surah_audio)
  audio_url     TEXT NOT NULL,
  duration_ms   INTEGER,
  segments      BLOB,                    -- packed varint stream (word_idx u8, start u24, end u24)
  PRIMARY KEY (recitation_id, verse_id)
) WITHOUT ROWID;

CREATE TABLE surah_audio (
  recitation_id INTEGER NOT NULL,
  surah_id      INTEGER NOT NULL,
  audio_url     TEXT NOT NULL,
  duration_s    INTEGER,
  PRIMARY KEY (recitation_id, surah_id)
) WITHOUT ROWID;
"""


# --- segment packing -------------------------------------------------------
# Each tuple is [word_index, start_ms, end_ms] (sometimes with extra fields).
# Pack as little-endian: u8 word_idx, u24 start_ms, u24 end_ms (7 bytes each).
def _pack_segments(segs: list[list[int]]) -> bytes:
    parts: list[bytes] = []
    for s in segs:
        if len(s) < 3:
            continue
        w = max(0, min(255, int(s[0])))
        start = max(0, min(0xFFFFFF, int(s[1])))
        end = max(0, min(0xFFFFFF, int(s[2])))
        # Pack: u8 + 3 bytes (start, little-endian) + 3 bytes (end, little-endian)
        parts.append(bytes([
            w,
            start & 0xFF, (start >> 8) & 0xFF, (start >> 16) & 0xFF,
            end & 0xFF, (end >> 8) & 0xFF, (end >> 16) & 0xFF,
        ]))
    return b"".join(parts)


def _populate_catalog(conn: sqlite3.Connection) -> dict[int, dict]:
    rows = []
    info_map: dict[int, dict] = {}
    catalog = maybe_read_json("audio/recitations.json")
    if isinstance(catalog, list):
        for entry in catalog:
            rid = entry.get("id")
            if not isinstance(rid, int):
                continue
            info_map[rid] = entry
            rows.append((
                rid,
                entry.get("reciter"),
                entry.get("name"),
                entry.get("style"),
                entry.get("audio_format"),
                None,                       # url_template (filled when known)
                entry.get("segments_count") or 0,
                entry.get("files_count"),
                entry.get("relative_path"),
            ))
    conn.executemany(
        "INSERT INTO recitations (recitation_id, reciter, name, style, audio_format, "
        "url_template, segments_count, files_count, relative_path) "
        "VALUES (?,?,?,?,?,?,?,?,?)",
        rows,
    )
    conn.commit()
    return info_map


_AYAH_FILE_RE = re.compile(r"^ayah-recitation.*\.json$")


def _populate_per_ayah(conn: sqlite3.Connection, info_map: dict[int, dict]) -> None:
    rec_dir = DATA_ROOT / "recitations"
    if not rec_dir.exists():
        return
    rows: list[tuple] = []
    surah_rows: list[tuple] = []

    for entry in sorted(rec_dir.iterdir()):
        if not entry.is_dir() or not entry.name.isdigit():
            continue
        rid = int(entry.name)
        for fname in os.listdir(entry):
            full = entry / fname
            if not fname.endswith(".json"):
                continue

            if _AYAH_FILE_RE.match(fname):
                with open(full, encoding="utf-8") as f:
                    data = json.load(f)
                if not isinstance(data, dict):
                    continue
                for k, v in data.items():
                    if not isinstance(v, dict):
                        continue
                    if ":" in k:
                        try:
                            s, a = parse_verse_key(k)
                        except ValueError:
                            continue
                        url = v.get("audio_url")
                        if not url:
                            continue
                        dur = v.get("duration")
                        segs = v.get("segments")
                        seg_blob = _pack_segments(segs) if isinstance(segs, list) else None
                        rows.append((rid, verse_id(s, a), url, int(dur) if isinstance(dur, int) else None, seg_blob))

            elif fname == "surah.json":
                with open(full, encoding="utf-8") as f:
                    data = json.load(f)
                if not isinstance(data, dict):
                    continue
                for k, v in data.items():
                    if not isinstance(v, dict) or not k.isdigit():
                        continue
                    sid = int(k)
                    url = v.get("audio_url")
                    if not url:
                        continue
                    surah_rows.append((rid, sid, url, v.get("duration")))

            elif fname == "segments.json":
                with open(full, encoding="utf-8") as f:
                    data = json.load(f)
                if not isinstance(data, dict):
                    continue
                for k, segs in data.items():
                    if ":" not in k or not isinstance(segs, list):
                        continue
                    try:
                        s, a = parse_verse_key(k)
                    except ValueError:
                        continue
                    rows.append((rid, verse_id(s, a), "", None, _pack_segments(segs)))

            if len(rows) >= 50_000:
                conn.executemany(
                    "INSERT OR REPLACE INTO recitation_audio (recitation_id, verse_id, audio_url, duration_ms, segments) "
                    "VALUES (?,?,?,?,?)",
                    rows,
                )
                rows.clear()

    if rows:
        conn.executemany(
            "INSERT OR REPLACE INTO recitation_audio (recitation_id, verse_id, audio_url, duration_ms, segments) "
            "VALUES (?,?,?,?,?)",
            rows,
        )
    if surah_rows:
        conn.executemany(
            "INSERT OR REPLACE INTO surah_audio (recitation_id, surah_id, audio_url, duration_s) "
            "VALUES (?,?,?,?)",
            surah_rows,
        )
    conn.commit()


def build(out_dir: Path) -> Path:
    db_path = out_dir / "audio.db"
    print(f"[audio] building {db_path}")
    conn = open_db(db_path)
    try:
        with step("schema"):
            conn.executescript(SCHEMA)
        with step("catalog"):
            info_map = _populate_catalog(conn)
        with step("per-ayah audio + segments + surah audio"):
            _populate_per_ayah(conn, info_map)
    finally:
        with step("vacuum"):
            finalize_db(conn)
    print(f"[audio] {db_path.stat().st_size / 1024 / 1024:.1f} MB")
    return db_path

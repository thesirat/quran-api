"""
Merge core + audio + resources + translations into a single quran.db.
tafsirs.db is intentionally NOT merged — it's the cold giant (~75% of corpus
size, ~10% of traffic) and benefits from staying isolated for independent
rebuild + mmap eviction control.

Usage:
    python -m scripts.build_db.consolidate --in dist/ --out dist/

Result: dist/quran.db contains every table+index+virtual-table from the four
component DBs. The originals stay in place; the Go runtime auto-detects
quran.db and prefers it when present.

Caveats handled:
  - FTS5 virtual tables: detected via sqlite_master.sql LIKE '%VIRTUAL TABLE%';
    rebuilt with CREATE VIRTUAL TABLE then re-populated via INSERT.
  - sqlite_*-prefixed shadow tables (FTS5 internals): skipped; they're
    auto-managed by the virtual table.
  - Tables with WITHOUT ROWID: preserved by copying the original CREATE
    statement verbatim, then INSERT INTO ... SELECT.
  - Indexes: created after data load to avoid index-build overhead per row.

Run after the per-component builders. The Makefile `consolidate` target
chains them: corpus → consolidate.
"""
from __future__ import annotations

import argparse
import sqlite3
import sys
from pathlib import Path
from typing import Iterator

from .common import finalize_db, open_db, step

# tafsirs is intentionally excluded.
COMPONENTS = ("core", "audio", "resources", "translations")


def _component_objects(src: sqlite3.Connection) -> Iterator[tuple[str, str, str]]:
    """Yield (type, name, sql) for every user-defined object in src.

    Skips sqlite_*-prefixed internal tables (FTS5 shadow storage etc.) —
    creating the parent virtual table re-creates them automatically.
    """
    rows = src.execute(
        "SELECT type, name, sql FROM sqlite_master "
        "WHERE name NOT LIKE 'sqlite_%' AND sql IS NOT NULL "
        "ORDER BY CASE type WHEN 'table' THEN 1 WHEN 'index' THEN 2 ELSE 3 END, name"
    ).fetchall()
    for typ, name, sql in rows:
        if name.startswith("sqlite_"):
            continue
        # FTS5 shadow tables show up with auto-created CREATE statements;
        # they're managed by the virtual table.
        if "_fts_" in name and typ == "table" and sql.startswith("CREATE TABLE "):
            continue
        yield typ, name, sql


def _table_columns(src: sqlite3.Connection, table: str) -> list[str]:
    return [r[1] for r in src.execute(f'PRAGMA table_info("{table}")')]


def _is_virtual(sql: str) -> bool:
    return "VIRTUAL TABLE" in sql.upper()


def merge(in_dir: Path, out_dir: Path) -> Path:
    target = out_dir / "quran.db"
    if target.exists():
        target.unlink()
    out = open_db(target)

    for component in COMPONENTS:
        src_path = in_dir / f"{component}.db"
        if not src_path.exists():
            print(f"  ! skip {component}: {src_path} missing", file=sys.stderr)
            continue
        with step(f"merge {component}"):
            src = sqlite3.connect(f"file:{src_path}?mode=ro", uri=True)
            try:
                # Phase 1: tables (real + virtual). Indexes deferred.
                tables = []
                vtables = []
                indexes = []
                for typ, name, sql in _component_objects(src):
                    if typ == "table":
                        if _is_virtual(sql):
                            vtables.append((name, sql))
                        else:
                            tables.append((name, sql))
                    elif typ == "index":
                        indexes.append((name, sql))

                # 1a. Real tables
                for name, sql in tables:
                    try:
                        out.execute(sql)
                    except sqlite3.OperationalError as e:
                        if "already exists" in str(e):
                            print(f"    ! conflict on {name}: {e}", file=sys.stderr)
                            continue
                        raise

                # 1b. Virtual tables (FTS5 etc.)
                for name, sql in vtables:
                    try:
                        out.execute(sql)
                    except sqlite3.OperationalError as e:
                        if "already exists" in str(e):
                            continue
                        raise

                # Phase 2: bulk-copy data. ATTACH + INSERT…SELECT works for
                # plain tables but holds locks across virtual-table inserts;
                # safer to stream rows over the Python boundary.
                for name, _sql in tables + vtables:
                    cols = _table_columns(src, name)
                    if not cols:
                        continue
                    col_list = ", ".join(f'"{c}"' for c in cols)
                    placeholders = ", ".join("?" * len(cols))
                    src_cur = src.execute(f'SELECT {col_list} FROM "{name}"')
                    insert = f'INSERT INTO main."{name}" ({col_list}) VALUES ({placeholders})'
                    batch = []
                    for row in src_cur:
                        batch.append(row)
                        if len(batch) >= 5_000:
                            out.executemany(insert, batch)
                            batch.clear()
                    if batch:
                        out.executemany(insert, batch)
                    out.commit()

                # Phase 3: indexes (after data load)
                for name, sql in indexes:
                    try:
                        out.execute(sql)
                    except sqlite3.OperationalError as e:
                        if "already exists" in str(e):
                            continue
                        raise

                out.commit()
            finally:
                src.close()

    with step("vacuum"):
        finalize_db(out)
    print(f"[consolidate] {target} → {target.stat().st_size / 1024 / 1024:.1f} MB")
    return target


def main() -> int:
    p = argparse.ArgumentParser(description="Merge component DBs into one quran.db")
    p.add_argument("--in", dest="src", type=Path, default=Path("dist"))
    p.add_argument("--out", dest="dst", type=Path, default=Path("dist"))
    args = p.parse_args()
    merge(args.src, args.dst)
    return 0


if __name__ == "__main__":
    sys.exit(main())

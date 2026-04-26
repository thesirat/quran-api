"""Shared helpers used by every corpus builder."""
from __future__ import annotations

import json
import sqlite3
import time
from contextlib import contextmanager
from pathlib import Path
from typing import Iterator

REPO_ROOT = Path(__file__).resolve().parents[2]
DATA_ROOT = REPO_ROOT / "data"
DEFAULT_OUT = REPO_ROOT / "dist"


def verse_id(surah: int, ayah: int) -> int:
    """Canonical 18-bit verse id (surah * 1000 + ayah). Sortable, monotonic."""
    return surah * 1000 + ayah


def parse_verse_key(key: str) -> tuple[int, int]:
    s, a = key.split(":", 1)
    return int(s), int(a)


def parse_word_key(key: str) -> tuple[int, int, int]:
    s, a, w = key.split(":", 2)
    return int(s), int(a), int(w)


def open_db(path: Path) -> sqlite3.Connection:
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.exists():
        path.unlink()
    conn = sqlite3.connect(path)
    conn.executescript(
        """
        PRAGMA journal_mode = OFF;       -- build mode: no WAL needed
        PRAGMA synchronous   = OFF;
        PRAGMA temp_store    = MEMORY;
        PRAGMA cache_size    = -200000;  -- 200 MB
        PRAGMA encoding      = 'UTF-8';
        """
    )
    return conn


def finalize_db(conn: sqlite3.Connection) -> None:
    """Compact + analyze + tighten before closing."""
    conn.executescript(
        """
        PRAGMA optimize;
        ANALYZE;
        VACUUM;
        """
    )
    conn.close()


def read_json(rel: str | Path) -> object:
    path = DATA_ROOT / rel if not Path(rel).is_absolute() else Path(rel)
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def maybe_read_json(rel: str | Path) -> object | None:
    try:
        return read_json(rel)
    except FileNotFoundError:
        return None


import re as _re


# --- HTML hygiene ------------------------------------------------------------
#
# Sanitization is done at corpus-build time so the runtime never has to parse
# tafsir HTML. We make exactly three minimally-invasive transforms — the goal
# is safety + bandwidth, not full sanitization (we trust QUL as a source).
#
#   1. Add `loading="lazy"` to <img> tags missing it.
#   2. Add `rel="noopener noreferrer"` to external <a target="_blank">.
#   3. Strip QUL-internal tracking/script tags (defense in depth).
#
# Tafsir corpora are large (~1 GB raw) so we use compiled regex rather than
# a real HTML parser. The transforms are idempotent — running twice is a no-op.

_IMG_TAG_RE = _re.compile(r"<img\b([^>]*)>", _re.IGNORECASE)
_LOADING_ATTR_RE = _re.compile(r"\bloading\s*=", _re.IGNORECASE)

_A_TAG_RE = _re.compile(r"<a\b([^>]*)>", _re.IGNORECASE)
_TARGET_BLANK_RE = _re.compile(r'target\s*=\s*["\']?_blank', _re.IGNORECASE)
_REL_ATTR_RE = _re.compile(r'\brel\s*=', _re.IGNORECASE)

_SCRIPT_RE = _re.compile(r"<script\b[^>]*>.*?</script>", _re.IGNORECASE | _re.DOTALL)
_STYLE_RE = _re.compile(r"<style\b[^>]*>.*?</style>", _re.IGNORECASE | _re.DOTALL)
_ON_HANDLER_RE = _re.compile(r"\son[a-z]+\s*=\s*(['\"])[^'\"]*\1", _re.IGNORECASE)


def sanitize_html(s: str) -> str:
    """Apply build-time HTML hygiene to a tafsir HTML blob.

    Idempotent. Returns s unchanged if it doesn't look like HTML
    (no `<` byte) — handful of tafsirs ship plain text.
    """
    if not s or "<" not in s:
        return s

    # 1. Strip dangerous embedded code blocks.
    s = _SCRIPT_RE.sub("", s)
    s = _STYLE_RE.sub("", s)
    # 2. Strip inline event handlers (onclick, onerror, etc.).
    s = _ON_HANDLER_RE.sub("", s)

    # 3. <img> → add loading="lazy" if missing.
    def _img(m: _re.Match) -> str:
        attrs = m.group(1)
        if _LOADING_ATTR_RE.search(attrs):
            return m.group(0)
        # Insert before the closing >.
        sep = "" if attrs.endswith(" ") or attrs == "" else " "
        return f'<img{attrs}{sep}loading="lazy">'

    s = _IMG_TAG_RE.sub(_img, s)

    # 4. <a target="_blank"> → ensure rel includes noopener noreferrer.
    def _a(m: _re.Match) -> str:
        attrs = m.group(1)
        if not _TARGET_BLANK_RE.search(attrs):
            return m.group(0)
        if _REL_ATTR_RE.search(attrs):
            # Caller-provided rel — we don't try to merge; QUL data we've seen
            # never sets a rel, so this branch is rare.
            return m.group(0)
        sep = "" if attrs.endswith(" ") or attrs == "" else " "
        return f'<a{attrs}{sep}rel="noopener noreferrer">'

    s = _A_TAG_RE.sub(_a, s)
    return s


@contextmanager
def step(name: str) -> Iterator[None]:
    print(f"  → {name} ...", end="", flush=True)
    t0 = time.perf_counter()
    yield
    dt = time.perf_counter() - t0
    print(f" done ({dt:.2f}s)")


def write_manifest(out_dir: Path, components: dict[str, dict]) -> None:
    """Merge new components into manifest.json (preserves untouched targets)."""
    import hashlib

    manifest_path = out_dir / "manifest.json"
    manifest: dict
    if manifest_path.exists():
        try:
            manifest = json.loads(manifest_path.read_text())
        except (OSError, json.JSONDecodeError):
            manifest = {}
    else:
        manifest = {}

    manifest["corpus_version"] = time.strftime("%Y.%m.%d")
    manifest["built_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    manifest.setdefault("components", {})

    for name, info in components.items():
        path = out_dir / info["filename"]
        if not path.exists():
            continue
        h = hashlib.sha256()
        with open(path, "rb") as f:
            for chunk in iter(lambda: f.read(1 << 20), b""):
                h.update(chunk)
        manifest["components"][name] = {
            "filename": info["filename"],
            "size_bytes": path.stat().st_size,
            "sha256": h.hexdigest(),
            **{k: v for k, v in info.items() if k not in {"filename"}},
        }
    out_dir.mkdir(parents=True, exist_ok=True)
    manifest_path.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    print(f"  → manifest written to {manifest_path}")

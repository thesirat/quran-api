"""
Orchestrator: build any subset of the SQLite corpus.

Examples:
    python3 -m scripts.build_db                         # build everything
    python3 -m scripts.build_db --target core
    python3 -m scripts.build_db --target translations,tafsirs --out ./dist
"""
from __future__ import annotations

import argparse
import sys
from pathlib import Path

from .common import DEFAULT_OUT, write_manifest
from . import build_audio, build_core, build_resources, build_tafsirs, build_translations

ALL_TARGETS = ("core", "translations", "tafsirs", "audio", "resources")


def main() -> int:
    p = argparse.ArgumentParser(description="Build the v2 SQLite corpus.")
    p.add_argument("--target", default="all", help=f"Comma-separated subset of: {','.join(ALL_TARGETS)} | all")
    p.add_argument("--out", type=Path, default=DEFAULT_OUT, help=f"Output directory (default: {DEFAULT_OUT})")
    args = p.parse_args()

    if args.target == "all":
        targets = ALL_TARGETS
    else:
        targets = tuple(t.strip() for t in args.target.split(",") if t.strip())
        for t in targets:
            if t not in ALL_TARGETS:
                p.error(f"unknown target: {t} (valid: {', '.join(ALL_TARGETS)})")

    args.out.mkdir(parents=True, exist_ok=True)
    print(f"Building targets={list(targets)} → {args.out.resolve()}")

    components: dict[str, dict] = {}

    if "core" in targets:
        path = build_core.build(args.out)
        components["core"] = {"filename": path.name}
    if "translations" in targets:
        path = build_translations.build(args.out)
        components["translations"] = {"filename": path.name}
    if "tafsirs" in targets:
        path = build_tafsirs.build(args.out)
        components["tafsirs"] = {"filename": path.name}
    if "audio" in targets:
        path = build_audio.build(args.out)
        components["audio"] = {"filename": path.name}
    if "resources" in targets:
        path = build_resources.build(args.out)
        components["resources"] = {"filename": path.name}

    if components:
        write_manifest(args.out, components)
    print("✓ build complete")
    return 0


if __name__ == "__main__":
    sys.exit(main())

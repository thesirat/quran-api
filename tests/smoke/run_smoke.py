#!/usr/bin/env python3
"""
Smoke / regression harness for the v2 API.

Workflow:
    1. `capture` snapshots a known-good response set into a fixtures dir.
    2. `replay`  asserts a running server still matches that snapshot.
    3. `diff`    compares two captures (handy when bumping the schema).

Usage:
    # Snapshot a known-good baseline
    python3 tests/smoke/run_smoke.py capture --base http://localhost:8181 --out tests/smoke/fixtures-baseline

    # Verify a server still matches that baseline
    python3 tests/smoke/run_smoke.py replay --base http://localhost:8181 --against tests/smoke/fixtures-baseline

    # Diff two captures
    python3 tests/smoke/run_smoke.py diff tests/smoke/fixtures-baseline tests/smoke/fixtures-new
"""
from __future__ import annotations

import argparse
import json
import sys
import time
from pathlib import Path
from typing import Any

import requests

ROOT = Path(__file__).resolve().parent
FIXTURES = ROOT / "fixtures.json"


# Field paths whose values may legitimately drift between captures.
TOLERATED_DIFFS = {
    "*.error.detail",
    # word lists may carry extra script columns
    "*.data.*.code_v1",
    "*.data.*.code_v2",
    "*.data.*.text_indopak",
    # Translations footnotes may serialize numeric/string ids subtly differently.
    "*.data.*.footnotes.*.id",
}


def fetch(base: str, path: str) -> tuple[int, dict | list | str]:
    url = base.rstrip("/") + path
    r = requests.get(url, timeout=30)
    body: Any
    try:
        body = r.json()
    except ValueError:
        body = r.text
    return r.status_code, body


def cmd_capture(args: argparse.Namespace) -> int:
    fixtures = json.loads(FIXTURES.read_text())
    out_dir = Path(args.out)
    out_dir.mkdir(parents=True, exist_ok=True)
    for fx in fixtures:
        status, body = fetch(args.base, fx["path"])
        path = out_dir / f"{fx['name']}.json"
        path.write_text(json.dumps({"status": status, "body": body}, ensure_ascii=False, indent=2))
        print(f"  ✓ {fx['path']}  → {fx['name']}.json  ({status})")
    return 0


def _normalize(v: Any) -> Any:
    """Cheap normalization: sort lists of dicts by their canonical key."""
    if isinstance(v, dict):
        return {k: _normalize(v[k]) for k in sorted(v)}
    if isinstance(v, list):
        return [_normalize(x) for x in v]
    return v


def _diff(a: Any, b: Any, path: str = "") -> list[tuple[str, str, str]]:
    """Recursive diff. Returns [(path, lhs, rhs)] for value mismatches."""
    if type(a) is not type(b):
        return [(path, repr(a)[:80], repr(b)[:80])]
    if isinstance(a, dict):
        diffs = []
        for k in sorted(set(a.keys()) | set(b.keys())):
            if k not in a:
                diffs.append((f"{path}.{k}", "<missing>", repr(b[k])[:80]))
            elif k not in b:
                diffs.append((f"{path}.{k}", repr(a[k])[:80], "<missing>"))
            else:
                diffs += _diff(a[k], b[k], f"{path}.{k}")
        return diffs
    if isinstance(a, list):
        if len(a) != len(b):
            return [(f"{path}.len", str(len(a)), str(len(b)))]
        diffs = []
        for i, (x, y) in enumerate(zip(a, b)):
            diffs += _diff(x, y, f"{path}[{i}]")
        return diffs
    if a != b:
        return [(path, repr(a)[:80], repr(b)[:80])]
    return []


def cmd_diff(args: argparse.Namespace) -> int:
    a_dir, b_dir = Path(args.a), Path(args.b)
    fixtures = json.loads(FIXTURES.read_text())
    failed = 0
    for fx in fixtures:
        name = fx["name"]
        a_path = a_dir / f"{name}.json"
        b_path = b_dir / f"{name}.json"
        if not a_path.exists() or not b_path.exists():
            print(f"  ⚠ {name}: missing capture in {'A' if not a_path.exists() else 'B'}")
            continue
        a = json.loads(a_path.read_text())
        b = json.loads(b_path.read_text())
        diffs = _diff(_normalize(a), _normalize(b))
        if not diffs:
            print(f"  ✓ {name}")
            continue
        failed += 1
        print(f"  ✗ {name} ({len(diffs)} diffs)")
        for p, x, y in diffs[:5]:
            print(f"      {p}: {x} != {y}")
        if len(diffs) > 5:
            print(f"      ... and {len(diffs) - 5} more")
    return 1 if failed else 0


def cmd_replay(args: argparse.Namespace) -> int:
    fixtures = json.loads(FIXTURES.read_text())
    against = Path(args.against)
    failed = 0
    durations = []
    for fx in fixtures:
        captured = json.loads((against / f"{fx['name']}.json").read_text())
        t0 = time.perf_counter()
        status, body = fetch(args.base, fx["path"])
        durations.append((time.perf_counter() - t0) * 1000)
        diffs = _diff(_normalize({"status": captured["status"], "body": captured["body"]}),
                      _normalize({"status": status, "body": body}))
        if not diffs:
            print(f"  ✓ {fx['name']}")
        else:
            failed += 1
            print(f"  ✗ {fx['name']} ({len(diffs)} diffs)")
            for p, x, y in diffs[:3]:
                print(f"      {p}: {x} != {y}")
    if durations:
        durations.sort()
        n = len(durations)
        print(f"\nLatency: p50={durations[n//2]:.1f}ms  p95={durations[int(n*0.95)]:.1f}ms  max={durations[-1]:.1f}ms")
    return 1 if failed else 0


def main() -> int:
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)

    p_capture = sub.add_parser("capture", help="Capture fixtures from a running server")
    p_capture.add_argument("--base", required=True)
    p_capture.add_argument("--out", required=True)
    p_capture.set_defaults(func=cmd_capture)

    p_diff = sub.add_parser("diff", help="Diff two captured fixture sets")
    p_diff.add_argument("a")
    p_diff.add_argument("b")
    p_diff.set_defaults(func=cmd_diff)

    p_replay = sub.add_parser("replay", help="Replay fixtures against a running server")
    p_replay.add_argument("--base", required=True)
    p_replay.add_argument("--against", required=True)
    p_replay.set_defaults(func=cmd_replay)

    args = ap.parse_args()
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main())

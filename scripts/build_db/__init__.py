"""
Build the v2 SQLite corpus from the JSON tree under ``data/``.

Each module under this package owns one output ``.db`` file.

Usage::

    python3 -m scripts.build_db --target core
    python3 -m scripts.build_db --target all      # default
    python3 -m scripts.build_db --out ./dist

All databases are built read-only-by-design: the runtime never writes; sync
re-runs this script and atomically swaps files.
"""

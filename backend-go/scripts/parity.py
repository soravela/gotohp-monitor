#!/usr/bin/env python3
"""Cross-language parity check: Go pipeline vs the Python reference implementation.

Generates fixtures, computes the expected result with app/catalog.py, runs the Go
parity binary on the same fixture, and diffs the JSON.
"""
from __future__ import annotations

import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "backend"))

from app import catalog  # noqa: E402

GO_BIN = ROOT / "backend-go" / "parity"


def py_rows(fx: dict) -> list[dict]:
    rows = []
    for a in fx["rows"]:
        rel = a["rel"]
        d = rel.split("/", 1)[0] if "/" in rel else ""
        rows.append(
            {
                "id": a["id"],
                "rel": rel,
                "dir": d,
                "name": rel.rsplit("/", 1)[-1],
                "ext": a["ext"],
                "kind": a["kind"],
                "size": a["size"],
                "status": a["status"],
                "reason": a.get("reason", "new"),
                "live_role": a.get("live_role") or None,
                "live_pair_id": a.get("live_pair_id") or None,
                "dup_of": 0,
                "media_key": "",
                "last_error": "",
                "attempts": 0,
                "uploaded_at": "",
                "syno_item_id": 0,
                "source": a.get("source", "synology"),
            }
        )
    return rows


def py_compute(fx: dict) -> dict:
    rows = py_rows(fx)
    byid = {r["id"]: r for r in rows}
    st = {
        "upload_include": fx["settings"]["UploadInclude"],
        "upload_exclude": fx["settings"]["UploadExclude"],
        "include_video": fx["settings"]["IncludeVideo"],
        "live_photos": fx["settings"]["LivePhotos"],
        "album_mode": fx["settings"]["AlbumMode"],
    }
    units = catalog.build_units(rows, byid, st, None)
    queued = {aid for u in units for aid in u["pending_ids"]}
    total = catalog._empty()
    mounts: dict[str, dict[str, int]] = {}
    kinds: dict[str, int] = {}
    for row in rows:
        state = catalog._row_state(row, queued)
        catalog._add(total, row, state)
        mount = row["rel"].split("/", 1)[0]
        mounts.setdefault(mount, catalog._empty())
        catalog._add(mounts[mount], row, state)
        kinds[row["kind"]] = kinds.get(row["kind"], 0) + 1
    total["units"] = len(units)
    total["live_units"] = sum(1 for u in units if u["kind"] == "live")
    return {
        "units": [
            {
                "kind": u["kind"],
                "rels": u["rels"],
                "asset_ids": u["asset_ids"],
                "pending_ids": u["pending_ids"],
                "size": u["size"],
                "album": u["album"],
            }
            for u in units
        ],
        "total": total,
        "mounts": mounts,
        "kinds": kinds,
        "queued": len(queued),
    }


FIXTURES = [
    {
        "name": "plain-files",
        "rows": [
            {"id": 1, "rel": "Photos/a.jpg", "ext": "jpg", "kind": "photo", "size": 100, "status": "pending"},
            {"id": 2, "rel": "Photos/b.jpg", "ext": "jpg", "kind": "photo", "size": 200, "status": "uploaded"},
            {"id": 3, "rel": "Photos/c.mp4", "ext": "mp4", "kind": "video", "size": 300, "status": "pending"},
            {"id": 4, "rel": "Other/d.jpg", "ext": "jpg", "kind": "photo", "size": 50, "status": "failed"},
        ],
        "settings": {"UploadInclude": [""], "UploadExclude": [], "IncludeVideo": False, "LivePhotos": True, "AlbumMode": "root"},
        "mounts": ["Photos", "Other"],
    },
    {
        "name": "with-video",
        "rows": [
            {"id": 1, "rel": "Photos/a.jpg", "ext": "jpg", "kind": "photo", "size": 100, "status": "pending"},
            {"id": 2, "rel": "Photos/b.mp4", "ext": "mp4", "kind": "video", "size": 200, "status": "pending"},
            {"id": 3, "rel": "Photos/c.arw", "ext": "arw", "kind": "raw", "size": 300, "status": "pending"},
        ],
        "settings": {"UploadInclude": [""], "UploadExclude": [], "IncludeVideo": True, "LivePhotos": True, "AlbumMode": "root"},
        "mounts": ["Photos"],
    },
    {
        "name": "live-pair",
        "rows": [
            {"id": 1, "rel": "Photos/a.jpg", "ext": "jpg", "kind": "photo", "size": 100, "status": "pending", "live_role": "still", "live_pair_id": 2},
            {"id": 2, "rel": "Photos/a.mov", "ext": "mov", "kind": "video", "size": 50, "status": "pending", "live_role": "video", "live_pair_id": 1},
        ],
        "settings": {"UploadInclude": [""], "UploadExclude": [], "IncludeVideo": True, "LivePhotos": True, "AlbumMode": "root"},
        "mounts": ["Photos"],
    },
    {
        "name": "scope-exclude",
        "rows": [
            {"id": 1, "rel": "Photos/a.jpg", "ext": "jpg", "kind": "photo", "size": 100, "status": "pending"},
            {"id": 2, "rel": "Private/b.jpg", "ext": "jpg", "kind": "photo", "size": 100, "status": "pending"},
            {"id": 3, "rel": "Photos/Sub/c.jpg", "ext": "jpg", "kind": "photo", "size": 100, "status": "pending"},
        ],
        "settings": {"UploadInclude": [""], "UploadExclude": ["Private"], "IncludeVideo": False, "LivePhotos": True, "AlbumMode": "root"},
        "mounts": ["Photos", "Private"],
    },
    {
        "name": "live-still-uploaded",
        "rows": [
            {"id": 1, "rel": "Photos/a.jpg", "ext": "jpg", "kind": "photo", "size": 100, "status": "uploaded", "live_role": "still", "live_pair_id": 2},
            {"id": 2, "rel": "Photos/a.mov", "ext": "mov", "kind": "video", "size": 50, "status": "pending", "live_role": "video", "live_pair_id": 1},
        ],
        "settings": {"UploadInclude": [""], "UploadExclude": [], "IncludeVideo": True, "LivePhotos": True, "AlbumMode": "root"},
        "mounts": ["Photos"],
    },
]


def main() -> int:
    if not GO_BIN.exists():
        print(f"missing {GO_BIN}; build it with: go build -o parity ./cmd/parity", file=sys.stderr)
        return 2
    failures = 0
    for fx in FIXTURES:
        with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as fh:
            json.dump(fx, fh)
            fixture_path = fh.name
        try:
            expected = py_compute(fx)
            proc = subprocess.run([str(GO_BIN), fixture_path], capture_output=True, text=True)
            if proc.returncode != 0:
                print(f"[FAIL] {fx['name']}: go parity exited {proc.returncode}: {proc.stderr[:400]}")
                failures += 1
                continue
            actual = json.loads(proc.stdout)
            if expected == actual:
                print(f"[ OK ] {fx['name']}")
            else:
                failures += 1
                print(f"[FAIL] {fx['name']}")
                print("  expected:", json.dumps(expected, ensure_ascii=False, sort_keys=True)[:600])
                print("  actual  :", json.dumps(actual, ensure_ascii=False, sort_keys=True)[:600])
        finally:
            os.unlink(fixture_path)
    print("parity failures:", failures)
    return 1 if failures else 0


if __name__ == "__main__":
    raise SystemExit(main())

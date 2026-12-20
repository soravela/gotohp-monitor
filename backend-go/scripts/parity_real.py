#!/usr/bin/env python3
"""Compare the Go backend and the Python reference on a real database copy.

Starts the Go server against a copy of monitor-v1.db, then asks the Python
implementation for the same numbers and diffs the results.
"""
from __future__ import annotations

import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "backend"))

from app import catalog, paths  # noqa: E402

MOUNTS = ["Moments", "MobileBackup", "PhotoLibrary", "FromGoogle"]


def python_totals(db_path: str, mount_list: list[str]) -> dict:
    from app.config import Env
    from pathlib import Path as P

    env = Env(data_dir=P(db_path).parent, work_dir=P(db_path).parent / "work", library_root=P("/nonexistent"))
    settings = {
        "upload_include": [""],
        "upload_exclude": [],
        "include_video": True,
        "live_photos": True,
        "album_mode": "root",
    }
    rows = catalog._load_rows(env, mount_list)
    byid = {r["id"]: r for r in rows}
    units = catalog.build_units(rows, byid, settings, None)
    queued = {aid for u in units for aid in u["pending_ids"]}
    total = catalog._empty()
    for row in rows:
        catalog._add(total, row, catalog._row_state(row, queued))
    total["units"] = len(units)
    total["live_units"] = sum(1 for u in units if u["kind"] == "live")
    return {"total": total, "units": len(units), "rows": len(rows)}


def main() -> int:
    src = sys.argv[1] if len(sys.argv) > 1 else "/tmp/nas-live.db"
    go_bin = ROOT / "backend-go" / "gotohp-v2-local"
    if not go_bin.exists():
        print(f"missing {go_bin}", file=sys.stderr)
        return 2

    work = Path(tempfile.mkdtemp(prefix="parity-real-"))
    data_dir = work / "data"
    data_dir.mkdir(parents=True)
    shutil.copy(src, data_dir / "monitor-v1.db")
    lib = data_dir / "library"
    for m in MOUNTS:
        (lib / m).mkdir(parents=True, exist_ok=True)

    env = os.environ.copy()
    env.update({
        "DATA_DIR": str(data_dir),
        "AUTH_ENABLED": "false",
        "LIBRARY_ROOT": str(lib),
        "BACKGROUND_TASKS": "false",
        "PORT": "18399",
    })
    proc = subprocess.Popen([str(go_bin)], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    base = "http://127.0.0.1:8300"
    try:
        for _ in range(40):
            time.sleep(0.25)
            try:
                import urllib.request

                with urllib.request.urlopen(f"{base}/api/overview", timeout=2) as resp:
                    go_data = json.loads(resp.read().decode())
                break
            except Exception:
                continue
        else:
            print("go server did not start", file=sys.stderr)
            return 2

        py = python_totals(str(data_dir / "monitor-v1.db"), MOUNTS)
        go = go_data["library"]["total"]
        py_total = py["total"]

        print(f"{'metric':<14}{'python':>14}{'go':>14}   match")
        mismatches = 0
        for key in sorted(set(py_total) | set(go)):
            pv = py_total.get(key)
            gv = go.get(key)
            same = pv == gv
            if not same:
                mismatches += 1
            print(f"{key:<14}{str(pv):>14}{str(gv):>14}   {'OK' if same else 'DIFF'}")
        print(f"\nrows python={py['rows']} units python={py['units']} go_units={go.get('units')}")

        # latency check
        lat = []
        for _ in range(10):
            t0 = time.perf_counter()
            with urllib.request.urlopen(f"{base}/api/overview", timeout=5) as resp:
                resp.read()
            lat.append((time.perf_counter() - t0) * 1000)
        lat.sort()
        print(f"overview latency median={lat[len(lat)//2]:.3f}ms max={lat[-1]:.3f}ms")
        print("\nMISMATCHES:", mismatches)
        return 1 if mismatches else 0
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
        shutil.rmtree(work, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())

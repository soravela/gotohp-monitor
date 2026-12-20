#!/usr/bin/env python3
"""GotoHP Monitor 云端索引组件（gpmc 封装）。

这个脚本是 Go 后端与 gpmc 之间的适配层。gpmc 是 PyPI 上的独立包
(https://pypi.org/project/gpmc/)，协议实现完全交给它，本脚本只做三件事：

1. 读取 gotohp 凭据（由 Go 端解密后通过临时文件传入）；
2. 调用 gpmc 更新本地缓存（增量同步 + 断点续传）；
3. 把缓存里的云端条目以 JSON 输出给 Go 端。

这样做的原因：gpmc 的 Google Photos 移动端协议是逆向出来的，没有公开的
schema，Go 端重写一份等于复制一份易碎的逆向代码。调用官方包可以随时跟随
上游升级（pip install -U gpmc 即可），组件之间保持独立。

用法:
    gpmc_sync.py --auth-data-file <凭据文件> [--cache-dir <目录>]
                  [--proxy <代理>] [--timeout <秒>] [--incremental]

输出（stdout）为一个 JSON 对象:
    {"ok": true, "items": [...], "count": N, "updated": N, "deleted": N}
出错时:
    {"ok": false, "error": "..."}   (退出码 1)

进度：向 stderr 输出 NDJSON 行（Go 端只读 stderr，不读 stdout）:
    {"event": "progress", "items": N, "pages": P, "source": "hook"}

items 是「本次同步实际从 Google 请求到的条数」（每翻一页累加），不是缓存表
里的总行数——后者带着上次同步留下的全部条目，用来算速率会被基数污染。
pages 是已翻页数。Go 端按滑动窗口计算速率，这里不估算。

source 有两种：
  - "hook"   拦截到 gpmc 的进度回调，数值来自实际请求，最准确；
  - "poll"   回调没有触发（gpmc 内部结构变了），退回按缓存表行数估算。
"""

from __future__ import annotations

import argparse
import base64
import json
import os
import sqlite3
import sys
import threading
from concurrent.futures import ThreadPoolExecutor
import time
from pathlib import Path
from typing import Any

# gpmc.client 在导入时会调用 signal.signal(SIGINT, ...)。在后台线程里首次
# 导入会抛 ValueError 并覆盖主线程的信号处理器，所以导入前先把
# signal.signal 换成空实现。
_import_lock = threading.Lock()


def _load_gpmc_client() -> Any:
    """导入 gpmc.client.Client（线程安全）。"""
    module = sys.modules.get("gpmc.client")
    if module is not None:
        return module.Client
    with _import_lock:
        module = sys.modules.get("gpmc.client")
        if module is not None:
            return module.Client
        import signal

        original_signal = signal.signal
        signal.signal = lambda *args, **kwargs: None  # type: ignore[assignment]
        try:
            import gpmc.client as module
        finally:
            signal.signal = original_signal
        return module.Client


def _install_progress_hook(emit) -> bool:
    """把 gpmc.client 里的 Progress 换成会上报进度的子类。

    gpmc 每翻完一页都会调用 ``progress.update(task_id, updated=..., pages=...)``。
    子类化 Progress 并在 update() 里把字段写到 stderr，就能拿到「本次实际请求
    了多少条」——这个数字直接来自网络请求，不受缓存基数和批量写库抖动的影响。

    返回 False 表示 hook 没有装上（rich 缺失或 gpmc 内部结构变了），调用方应
    继续使用缓存表轮询作为兜底。
    """
    try:
        from rich.progress import Progress as _RichProgress
        import gpmc.client as gpmc_client
    except Exception:  # noqa: BLE001
        return False

    state = {"items": 0, "pages": 0, "last_emit": 0.0}

    class _ReportingProgress(_RichProgress):  # type: ignore[misc, valid-type]
        def update(self, task_id, **fields):  # type: ignore[override]
            super().update(task_id, **fields)
            try:
                task = self.tasks[task_id]
            except Exception:  # noqa: BLE001
                return
            items = int(task.fields.get("updated") or 0)
            pages = int(task.fields.get("pages") or 0)
            if items < state["items"]:
                # A new sync cycle resets the task's counters; keep the total.
                items = state["items"]
            state["items"], state["pages"] = items, pages
            now = time.monotonic()
            if now - state["last_emit"] >= 0.25 or pages != state.get("last_pages"):
                state["last_emit"] = now
                state["last_pages"] = pages
                emit({"event": "progress", "items": items, "pages": pages, "source": "hook"})

    gpmc_client.Progress = _ReportingProgress
    return True


def _dedup_to_sha1(dedup_key: str | None) -> str | None:
    """gpmc 的 dedup_key 是 urlsafe base64 的 20 字节哈希，转成十六进制 sha1。"""
    if not dedup_key:
        return None
    text = str(dedup_key).strip()
    if not text:
        return None
    try:
        raw = base64.urlsafe_b64decode(text + "=" * (-len(text) % 4))
    except Exception:  # noqa: BLE001
        return None
    return raw.hex() if len(raw) == 20 else None


def _read_auth_data(path: str) -> str:
    """读取 Go 端解密好的凭据文件。"""
    raw = Path(path).read_text(encoding="utf-8").strip()
    if not raw:
        raise RuntimeError("凭据文件是空的")
    return raw


def _build_client(auth_data: str, cache_dir: Path, proxy: str, timeout: int) -> Any:
    """按 Python v1.2 的方式构造 gpmc.Client。"""
    client_cls = _load_gpmc_client()
    client = client_cls(auth_data=auth_data, proxy=proxy, timeout=timeout, log_level="WARNING")
    cache_dir.mkdir(parents=True, exist_ok=True)
    client.cache_dir = cache_dir
    client.db_path = cache_dir / "storage.db"
    return client


def _watch_progress(db_path: Path, stop: threading.Event, emit) -> None:
    """轮询缓存库里的条目数，把进度报给调用方。"""
    while not stop.wait(0.5):
        if not db_path.is_file():
            continue
        try:
            conn = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
            try:
                count = int(
                    conn.execute(
                        "SELECT COUNT(*) FROM remote_media WHERE COALESCE(trash_timestamp, 0) = 0"
                    ).fetchone()[0]
                )
            finally:
                conn.close()
        except (sqlite3.DatabaseError, OSError):
            continue
        # Fallback only (see _install_progress_hook): the cache row count
        # includes items left by earlier syncs, so the Go side must not derive
        # a rate from it when hook-based numbers are available.
        emit({"event": "progress", "items": count, "pages": 0, "source": "poll"})


def _read_items(db_path: Path) -> list[dict[str, Any]]:
    """从 gpmc 缓存里读出云端条目，字段与 Python v1.2 的 gphotos_remote 保持一致。"""
    if not db_path.is_file():
        return []
    conn = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    conn.row_factory = sqlite3.Row
    try:
        rows = conn.execute(
            "SELECT media_key, dedup_key, file_name, size_bytes, utc_timestamp, "
            "server_creation_timestamp, is_micro_video FROM remote_media "
            "WHERE COALESCE(trash_timestamp, 0) = 0"
        ).fetchall()
    finally:
        conn.close()
    result: list[dict[str, Any]] = []
    for row in rows:
        ts = row["utc_timestamp"] or row["server_creation_timestamp"]
        if ts is not None:
            # gpmc may store integer seconds, milliseconds or a float; the Go
            # side expects whole seconds and rejects a JSON float for int64.
            ts = int(ts)
            if ts > 10**12:
                ts //= 1000
        result.append(
            {
                "media_key": row["media_key"],
                "dedup_key": row["dedup_key"] or "",
                "sha1": _dedup_to_sha1(row["dedup_key"]),
                "filename": row["file_name"] or "",
                "size": int(row["size_bytes"] or 0),
                "taken_at": ts,
                "is_live": bool(row["is_micro_video"]),
                "url": "",
            }
        )
    return result


def main() -> int:
    parser = argparse.ArgumentParser(description="GotoHP Monitor 云端索引组件")
    parser.add_argument("--auth-data-file", required=True, help="gotohp 凭据文件（明文，由调用方解密后写入）")
    parser.add_argument("--cache-dir", default="", help="gpmc 缓存目录（默认用 GP_CACHE_DIR 环境变量）")
    parser.add_argument("--proxy", default="", help="代理，例如 http://host:port")
    parser.add_argument("--timeout", type=int, default=60, help="单次请求超时（秒）")
    parser.add_argument("--max-sync-cycles", type=int, default=10, help="增量同步最多几轮")
    parser.add_argument("--get-url", default="", help="不更新缓存，只实时取指定 media_key 的下载地址")
    parser.add_argument("--thumb", default="", help="只实时拉取指定 media_key 的缩略图（base64 JPEG）")
    parser.add_argument("--size", default="sm", help="缩略图尺寸：sm 或 xl")
    args = parser.parse_args()

    def emit(payload: dict[str, Any]) -> None:
        """进度走 stderr，stdout 只留最终结果。"""
        sys.stderr.write(json.dumps(payload, separators=(",", ":")) + "\n")
        sys.stderr.flush()

    try:
        auth_data = _read_auth_data(args.auth_data_file)
        cache_dir = Path(args.cache_dir or os.environ.get("GP_CACHE_DIR") or "./gpmc-cache")

        # URL-only mode: resolve download URLs for specific media keys without
        # touching the cache. The Go downloader calls this per item right
        # before fetching, mirroring Python v1.2's gphotos_remote.url_of().
        if args.get_url:
            client = _build_client(auth_data, cache_dir, args.proxy, args.timeout)
            media_keys = [k.strip() for k in args.get_url.split(",") if k.strip()][:10]
            urls: dict[str, str] = {}
            emit_lock = threading.Lock()

            def _fetch_one(key: str) -> tuple[str, str]:
                try:
                    resp = client.api.get_download_urls(key)
                    node = (((resp.get("1") or {}).get("5") or {}).get("2") or {}) if isinstance(resp, dict) else {}
                    return key, str(node.get("5") or node.get("6") or "")
                except Exception as exc:  # noqa: BLE001
                    with emit_lock:
                        emit({"event": "url-error", "media_key": key, "error": f"{type(exc).__name__}: {exc}"})
                    return key, ""

            if media_keys:
                first_k, first_u = _fetch_one(media_keys[0])
                urls[first_k] = first_u
                rest = media_keys[1:]
                if rest:
                    with ThreadPoolExecutor(max_workers=min(len(rest), 8)) as pool:
                        for k, u in pool.map(_fetch_one, rest):
                            urls[k] = u
            json.dump({"ok": True, "urls": urls}, sys.stdout, separators=(",", ":"), ensure_ascii=False)
            sys.stdout.write("\n")
            sys.stdout.flush()
            return 0

        if args.thumb:
            client = _build_client(auth_data, cache_dir, args.proxy, args.timeout)
            bucket = "xl" if args.size == "xl" else "sm"
            width, height, crop = (1280, 1280, False) if bucket == "xl" else (160, 160, True)
            raw = client.api.get_thumbnail(args.thumb.strip(), width=width, height=height, force_jpeg=True, crop=crop)
            if not raw:
                raise RuntimeError("云端缩略图为空")
            json.dump(
                {"ok": True, "data_b64": base64.b64encode(raw).decode("ascii")},
                sys.stdout,
                separators=(",", ":"),
            )
            sys.stdout.write("\n")
            sys.stdout.flush()
            return 0

        client = _build_client(auth_data, cache_dir, args.proxy, args.timeout)
        db_path = Path(client.db_path)

        hooked = _install_progress_hook(emit)
        stop = threading.Event()
        watcher = None
        if not hooked:
            watcher = threading.Thread(
                target=_watch_progress, args=(db_path, stop, emit), daemon=True, name="gpmc-progress"
            )
            watcher.start()
        try:
            client.update_cache(show_progress=False, max_sync_cycles=args.max_sync_cycles)
        finally:
            stop.set()
            if watcher is not None:
                watcher.join(2)

        items = _read_items(db_path)
        json.dump(
            {"ok": True, "count": len(items), "items": items},
            sys.stdout,
            separators=(",", ":"),
            ensure_ascii=False,
        )
        sys.stdout.write("\n")
        sys.stdout.flush()
        return 0
    except Exception as exc:  # noqa: BLE001
        json.dump({"ok": False, "error": f"{type(exc).__name__}: {exc}"}, sys.stdout, ensure_ascii=False)
        sys.stdout.write("\n")
        sys.stdout.flush()
        return 1


if __name__ == "__main__":
    sys.exit(main())

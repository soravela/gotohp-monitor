<div align="center">

# GotoHP Monitor

### Back up your NAS photos to Google Photos in original quality — and download them back safely

[简体中文](README.md) · [English](README_EN.md) · [v0.9.1 Changelog](CHANGELOG.md)

![Go](https://img.shields.io/badge/Go-1.25-00ADD8?style=flat-square)
![Docker](https://img.shields.io/badge/Docker-linux%2Famd64-2496ED?style=flat-square)
![Memory](https://img.shields.io/badge/RAM-~48%20MB-16A34A?style=flat-square)
![License](https://img.shields.io/badge/License-MIT-64748B?style=flat-square)

> Single Go binary · SQLite WAL · Built-in web console · Read-only source mounts · Never deletes data on either side

</div>

---

## Why GotoHP Monitor?

Backing up NAS photos to Google Photos should be simple, safe, and never lose or duplicate a file. GotoHP Monitor reconciles both sides before transferring:

- **Original-quality uploads**: Full-resolution photos with Live Photo pairing, no recompression, no touching source files.
- **Safe cloud downloads**: Multi-threaded original downloads back to NAS, deduplicated and never overwriting existing files.
- **Resume anywhere**: Both uploads and downloads persist progress and continue after drops, pauses, or container restarts.
- **Anti-loop protection**: Files downloaded into `FromGoogle` are recognized as already backed up and never re-uploaded.

---

## Screenshots

| 16-Thread Original Upload | 16-Thread Cloud Download |
| :---: | :---: |
| ![Overview · 16-Thread Original-Quality Upload](docs/screenshots/overview-upload.jpg) | ![Overview · 16-Thread Cloud Download](docs/screenshots/overview-download.jpg) |

<details>
<summary>Show 3-step index refresh & reconciliation view</summary>

![Overview · 3-Step Index Refresh & Bidirectional Reconciliation](docs/screenshots/overview-sync.jpg)

</details>

---

## Highlights

### Reliable transfers
- **Resume support**: Large uploads and downloads pick up from the last confirmed offset after drops, pauses, or restarts.
- **Conflict self-healing**: Google 409 commit conflicts automatically trigger lower concurrency, jittered retries, and small low-concurrency Live Photo batches.
- **Bad files never block progress**: Corrupted and empty files go to **Library › Skipped** with an explanation and one-click **Restore**; replacing a file with a healthy copy on your NAS re-queues it automatically.

### Safety first
- Source photo folders are mounted `:ro`; delete flags are blocked in code.
- Downloads stage to hidden temp files and atomically hard-link into place with conflict-safe suffixes — existing files are never overwritten.
- Free-space guard (default **20 GB**) automatically stops downloads before filling your NAS.
- Uploads and downloads never run simultaneously; `FromGoogle` is excluded from upload by default.

### Easy to live with
- 16 threads by default, with live speed limits and overnight transfer windows (including cross-midnight ranges).
- New photos are appended to the active queue automatically while uploading or paused.
- Local duplicates and Live Photos are paired automatically; coverage counts only valid files and reaches **100%** once everything is backed up.
- Optional Synology Photos integration unlocks **Match NAS Albums**, 30s change detection, and fast HEIC thumbnails.
- Responsive web UI (desktop / iPad / mobile), instant Chinese/English switching, light/dark themes, and email alerts.

---

## Quick Start

### Option 1: Docker Compose (Recommended)

```bash
mkdir -p gotohp-monitor/{data,work}
mkdir -p /path/to/Photos/FromGoogle
chown -R 1026:100 gotohp-monitor /path/to/Photos/FromGoogle
```

Create `gotohp-monitor/compose.yaml` (full example in [deploy/compose.yaml](deploy/compose.yaml)):

```yaml
services:
  gotohp-monitor:
    image: ghcr.io/soravela/gotohp-monitor:0.9.1
    container_name: gotohp-monitor
    restart: unless-stopped
    init: true
    stop_grace_period: 20s
    user: "1026:100"                  # Match your host UID:GID
    environment:
      TZ: Asia/Shanghai
    volumes:
      # Read-only folders to back up (add as many as needed)
      - /path/to/Photos/Moments:/library/Moments:ro
      - /path/to/Photos/MobileBackup:/library/MobileBackup:ro
      # Cloud download destination (only writable mount; also mounted :ro for dedup)
      - /path/to/Photos/FromGoogle:/download_target:rw
      - /path/to/Photos/FromGoogle:/library/FromGoogle:ro
      # Database, encrypted credentials, and cache
      - ./data:/data
      - ./work:/work
    ports:
      - "8300:8300"
```

Start it:

```bash
cd gotohp-monitor && docker compose up -d
```

Open `http://<NAS_IP>:8300` and set an access password.

### Option 2: Synology Container Manager (GUI)

Create `/docker/gotohp-monitor/data`, `/docker/gotohp-monitor/work`, and `/Photos/FromGoogle` in **File Station**, then go to **Container Manager › Project › Create** and paste the `compose.yaml` above with your own paths and `UID:GID`.

### Option 3: Build from Source / Init Script

> To build `vendor/gotohp-cli` from source, apply `vendor/gotohp-cli-v0.11.1-upload-resume.patch` to upstream `xob0t/gotohp v0.11.1` (requires Go `1.27.4` or `GOTOOLCHAIN=auto`) and verify with `vendor/gotohp-cli.sha256`.

```bash
git clone --branch v0.11.1 https://github.com/xob0t/gotohp.git /tmp/gotohp-src
cd /tmp/gotohp-src && git apply /path/to/gotohp-monitor/vendor/gotohp-cli-v0.11.1-upload-resume.patch
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 go build -tags cli -trimpath -buildvcs=false -ldflags="-s -w" -o /path/to/gotohp-monitor/vendor/gotohp-cli .
cd /path/to/gotohp-monitor
chmod +x vendor/gotohp-cli && sha256sum -c vendor/gotohp-cli.sha256
docker buildx build --platform linux/amd64 -t gotohp-monitor:0.9.1 -f backend-go/Dockerfile --load .
```

You can also use [`scripts/init.sh`](scripts/init.sh) to generate folders and `compose.yaml`; `--reset` safely clears the database for testing without touching your photos.

---

## Usage Guide

### First-Time Setup (4 steps)

1. **Set a password**: Open `http://<NAS_IP>:8300` and create a password (min 6 chars; sessions stay valid for 30 days).
2. **Configure a proxy (optional)**: Under **Settings › Network** if needed to reach Google; leave blank for direct connections.
3. **Sign in to Google**: Under **Settings › Google Account**, copy the `oauth_token` cookie from `https://accounts.google.com/EmbeddedSetup` and paste it in.
4. **Connect Synology Photos (optional)**: Under **Settings › Synology Photos** to unlock album grouping, 30s change detection, and fast HEIC thumbnails.

### Everyday Use

| Action | What happens |
| :--- | :--- |
| **Start Upload / Start Download** | Refreshes stale indexes automatically before starting; no manual refresh needed |
| **Refresh Index** | Only needed when the queue is `0`, on first setup, or to preview diffs without transferring |
| **Upload Settings** | Folder scope, album mode, threads, videos, Live Photos, overnight window |
| **Download Settings** | Date range, Year/Month or Flat layout, threads, free-space guard (20 GB) |
| **Live Speed Limits** | **Settings › Network** — applies immediately to active transfers |
| **Library › Skipped** | Corrupted / empty files with reasons and one-click **Restore** |
| **Email Alerts** | Completion, failures, stops, auth expiry, and low-disk protection |

> **Do I need Synology Photos?** No — all core transfers and reconciliation work directly against `/library`. Logging in only adds album grouping, 30s API change detection, and HEIC thumbnails.

### Mode Comparison

| Feature | Mounts Only | With Synology Photos |
| :--- | :--- | :--- |
| Folder scan / SHA1 dedup / Live Photo pairing | Yes | Yes |
| Uploads / downloads / dedup | Yes (Root / Single Album) | + **Match NAS Albums** |
| Change detection | Local walk (≥ 5 min) | `SYNO.Foto.*` API (30s) |
| Thumbnails | Built-in JPG/PNG/WebP | Synology pre-generated (faster HEIC) |
| Environments | Synology / QNAP / UGREEN / Linux Docker | DSM 7.0+ with Synology Photos |

---

## FAQ

<details>
<summary>Do I still need to click "Refresh Index" manually?</summary>

Usually no — clicking **Start Upload / Start Download** refreshes stale indexes automatically. Only click it manually on first setup, when the queue is empty, or to preview changes without transferring.

</details>

<details>
<summary>What is in "Library › Skipped"?</summary>

Empty or corrupted files that Google Photos rejects. They are skipped automatically so they do not block completion; you can click **Restore** anytime, or replace them with valid files on your NAS to re-upload automatically.

</details>

<details>
<summary>Why does the coverage ring show 100%?</summary>

Coverage counts only valid uploadable files (excluding local duplicates, skipped, and ignored), so once all normal photos are backed up it shows **100%**.

</details>

<details>
<summary>Why is FromGoogle excluded from upload?</summary>

`FromGoogle` holds photos downloaded from Google Photos, already recognized as backed up via `_gp_` suffixes, YYYY/MM matching, and the download ledger. It is excluded by default with a confirmation prompt to prevent re-upload loops.

</details>

<details>
<summary>What must I keep when migrating?</summary>

Always back up `data/.secret.key` together with `data/` — Google credentials and encrypted page settings depend on it. You can use **Settings › Security › Factory Reset** or `./scripts/init.sh --reset -y` for a clean reset without touching NAS photos.

</details>

---

## Compatibility & Safety

- **NAS**: DSM 7.0 – 7.2+; `amd64` builds target `GOAMD64=v2` (no AVX2 needed), compatible with older Celeron/Ivy Bridge NAS models and modern Ryzen; ~48 MB resident RAM.
- **Safety**: Web password protection, `:ro` source mounts, encrypted credentials, redacted logs; never deletes data on either side.
- **Release notes**: [CHANGELOG.md](CHANGELOG.md) (bilingual).

## Development & License

```bash
cd backend-go
gofmt -l . && go vet ./... && go test -count=1 ./...
```

Licensed under [MIT License](LICENSE). Powered by [xob0t/gotohp](https://github.com/xob0t/gotohp) and [xob0t/gpmc](https://github.com/xob0t/gpmc).

<div align="center">

# GotoHP Monitor v0.9.1

[简体中文](README.md) | **English**

**Bidirectional Google Photos Sync & Reconciliation Console** built for Synology NAS and self-hosted Linux

Single Go Binary · SQLite (WAL) · Embedded Web UI · ~**48 MB** Resident Memory

</div>

---

Source of truth sits on your **Synology Photos** index and read-only local photo mounts. Upload new originals to Google Photos and safely download cloud-only items back to your NAS with strict deduplication — source mounts are physically read-only and no media files are ever deleted on either side.

## Screenshots

### Overview · 16-Thread Original-Quality Upload
Live per-file concurrency bars, transfer speed & ETA, upload/download mutual exclusion guard, and per-mount sync progress.

![Overview · 16-Thread Original-Quality Upload](docs/screenshots/overview-upload.jpg)

### Overview · 16-Thread Cloud Download
Real-time multi-threaded cloud download tracking with automatic `FromGoogle` deduplication.

![Overview · 16-Thread Cloud Download](docs/screenshots/overview-download.jpg)

### Overview · 3-Step Index Refresh & Bidirectional Reconciliation
Concurrent local scan, Google cloud index fetch, and queue diff calculation with independently cancelable progress bars.

![Overview · 3-Step Index Refresh & Bidirectional Reconciliation](docs/screenshots/overview-sync.jpg)

## Key Features

- **Original-Quality Upload & Live Photo Pairing**: Uploads originals via `gotohp`, automatically pairs matching `HEIC/JPG + MOV/MP4` Live Photos in the same folder (and uploads unmatched members as single files instead of skipping them), and supports Root / Single Album / NAS Album grouping modes.
- **Dynamic Upload Queue**: While an upload task is running or paused, newly added NAS photos discovered by incremental Synology indexing are automatically deduplicated by `asset_id` and appended to the active queue without interrupting ongoing batches.
- **16-Thread Concurrency & Mutual Exclusion**: Both upload and download default to **16 threads** (configurable `1–16` in the UI), with concurrent `gpmc` download URL prefetching and an integrated loopback rate-limiter. Upload and download are strictly mutually exclusive, with overnight time windows and live-adjustable bandwidth caps (`MB/s`).
- **SHA1 + Filename/Size Fallback Reconciliation & `FromGoogle` Matching**: Matches exact SHA1 and `media_key` first, then reconciles identical `filename + byte size` items across local and cloud catalogs. For the `FromGoogle` download mount, it also matches Google-reencoded items via `_gp_<sha1-or-mediaKey-digest prefix>` suffix and `YYYY/MM` filename, backfills both local and remote SHA1 into `download_ledger`, and falls back to marking remaining files under the download mount as already on Google — keeping downloaded items accurately at 100% "Backed up" even after a database reset.
- **Anti-Loop Download Guard & Instant Scope Toggles**: Cloud download mount (default `FromGoogle`) is excluded from upload by default with a confirmation prompt if toggled on; toggling already-hashed folders refreshes immediately without re-scanning the entire library.
- **Optional Synology Photos Integration**: Core scanning, SHA1 deduplication, Live Photo pairing, uploading, and downloading all work directly from mounted `/library` volumes without Synology credentials. Configuring a read-only `SYNO.Foto.*` user unlocks: ① **Match NAS Albums** uploads, ② lightweight **30s** API change detection (falls back automatically to `≥ 5m` local folder walk otherwise), and ③ fast HEIC thumbnails.
- **Multi-Device Responsive UI, Themes & Live Bilingual Switching**: Adapts across Desktop (wide sidebar), iPad (compact left rail with horizontal 3-step pipeline cards), and Mobile (bottom tab bar, card-style tables, and centered modals) with non-blocking navigation during index refreshes. Auto-detects browser language and system appearance, with **in-place, no-reload switching** for `English / 中文` and **Theme (`System / Light / Dark`)** under **Settings › Appearance & Language**, plus a language toggle on the sign-in screen.
- **Disk & Storage Safety**:
  - All source photo volumes are mounted `:ro` and delete flags are blocked in code;
  - Downloads stage to hidden temp files in a dedicated `:rw` target, validate SHA1, and atomically hard-link into place with `_gp_<sha1-or-mediaKey-digest prefix>` suffixes — existing files are never overwritten;
  - Pre-write disk space guard (default **20 GB** minimum free) auto-pauses downloads before filling a volume, paired with Linux `POSIX_FADV_DONTNEED` page-cache eviction;
  - Crash-safe SQLite storage with automatic recovery on restart; **both uploads and downloads support resume**, picking up where they left off after drops, pauses, or restarts; temporary conflicts retry automatically and orphan temp files are cleaned on startup;
  - Built-in **Factory Reset Container** automatically cancels any running index scans before wiping database state, logs, settings, and credentials cleanly without touching a single photo file on disk.
- **Responsive Apple-Style Email Alerts**: Covers 9 scenarios (SMTP test, upload/download completed, completed with failure summary, stopped, Google auth expired, and low disk space pause) with light/dark mode styling, mobile 2×2 stat cards, quiet hours, and proxy support.

---

## Quick Deployment (3 Options)

### Option 1: Docker Compose (Recommended)

Create host directories with matching ownership first so Docker does not create root-owned folders:

```bash
mkdir -p gotohp-monitor/{data/backups,data/import,data/gotohp,work}
mkdir -p /path/to/Photos/FromGoogle
chown -R 1026:100 gotohp-monitor /path/to/Photos/FromGoogle
```

Create `gotohp-monitor/compose.yaml` (see also [deploy/compose.yaml](deploy/compose.yaml)):

```yaml
services:
  gotohp-monitor:
    image: ghcr.io/soravela/gotohp-monitor:0.9.1
    container_name: gotohp-monitor
    restart: unless-stopped
    init: true
    stop_grace_period: 20s
    user: "1026:100"                  # Adjust UID:GID for your host (first Synology admin is usually 1026:100)
    environment:
      TZ: Asia/Shanghai
    volumes:
      # 1. Photo folders to back up (strictly :ro read-only; add as many as needed)
      - /path/to/Photos/Moments:/library/Moments:ro
      - /path/to/Photos/MobileBackup:/library/MobileBackup:ro
      # 2. Cloud download destination (only :rw mount; also mounted :ro under /library for deduplication)
      - /path/to/Photos/FromGoogle:/download_target:rw
      - /path/to/Photos/FromGoogle:/library/FromGoogle:ro
      # 3. Database, encrypted secrets & work cache
      - ./data:/data
      - ./work:/work
    ports:
      - "8300:8300"
```

Start the service:

```bash
cd gotohp-monitor && docker compose up -d
```

Open `http://<NAS_IP>:8300`, set your console password on first launch, configure proxy (if needed), sign in to Google Photos and Synology Photos under **Settings**, then click **Refresh Index** on **Overview**.

---

### Option 2: Synology Container Manager GUI (Zero CLI)

1. Create `/docker/gotohp-monitor/data`, `/docker/gotohp-monitor/work`, and `/Photos/FromGoogle` in **File Station**;
2. Open **Container Manager › Project › Create**;
3. Paste the `compose.yaml` above and update host paths and `UID:GID`;
4. Complete the wizard and visit `http://<NAS_IP>:8300`.

---

### Option 3: Build from Source / One-Click Init Script

> Source builds require a `gotohp-cli` binary supporting both `--events-jsonl` and chunked upload resume placed at `vendor/gotohp-cli`. The patch is kept at `vendor/gotohp-cli-v0.11.1-upload-resume.patch`; apply it to upstream `xob0t/gotohp` `v0.11.1`, then build and verify (upstream `go.mod` requires Go `1.27.4`, or `GOTOOLCHAIN=auto`):

```bash
git clone --branch v0.11.1 https://github.com/xob0t/gotohp.git /tmp/gotohp-src
cd /tmp/gotohp-src && git apply /path/to/gotohp-monitor/vendor/gotohp-cli-v0.11.1-upload-resume.patch
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 go build -tags cli -trimpath -buildvcs=false -ldflags="-s -w" -o /path/to/gotohp-monitor/vendor/gotohp-cli .
cd /path/to/gotohp-monitor
chmod +x vendor/gotohp-cli
sha256sum -c vendor/gotohp-cli.sha256   # on macOS: shasum -a 256 -c vendor/gotohp-cli.sha256

# 1. Build amd64 image (GOAMD64=v2 supports older Intel Synology CPUs)
docker buildx build --platform linux/amd64 -t gotohp-monitor:0.9.1 -f backend-go/Dockerfile --load .

# 2. Optional: initialize directories, compose.yaml and start in one command (omit --image to pull prebuilt GHCR image)
chmod +x scripts/init.sh
./scripts/init.sh --dir ./gotohp-monitor --photos /path/to/Photos --image gotohp-monitor:0.9.1 --puid 1026 --pgid 100
```

`scripts/init.sh` also supports `--reset` (plus `--wipe-auth` to clear saved Google/web credentials).

---

## Deployment Modes (Local-Only vs. Synology Enhanced)

All core transfer and reconciliation features run directly against your Docker `/library` mounts. **Synology Photos credentials are strictly optional**:

| Feature | Local Mounts Only (No Synology Login) | With Synology Photos Configured (Optional) |
| :--- | :--- | :--- |
| Folder scan / SHA1 deduplication / Live Photo pairing | **Supported** (direct mount scan) | **Supported** (disk scan + DSM metadata) |
| Original uploads / Cloud downloads / Deduplication | **Supported** (Root / Single Album) | **Unlocked**: **Match NAS Albums** upload grouping |
| Auto-detect new photos & Auto Upload | **Supported** (local folder walk, auto-clamped to `≥ 5m`) | **Upgraded**: lightweight `SYNO.Foto.*` API check (`30s` realtime, disk-friendly) |
| Library Thumbnails | Built-in JPG/PNG/WebP decoder | **Upgraded**: Synology pre-generated thumbs (**faster HEIC previews**) |
| Target Environments | Synology DSM / QNAP / UGREEN / Linux Docker | Synology DSM 7.0+ with Synology Photos |

---

## Quick Start & Usage Guide

### 1. 5-Step Initial Setup

1. **Open the Console, Set Password & Language**
   - Visit `http://<NAS_IP>:8300` in your browser and create an access password (minimum 6 characters; browser sessions stay signed in for **30 days**).
   - The UI auto-detects your browser language and system appearance; switch `中文 / English` **in-place without page reload or losing scroll position** on the sign-in screen or under **Settings › Appearance & Language**, where you can also choose **System / Light / Dark** theme.

2. **Configure Proxy (Optional)**
   - Go to **Settings › Network** if your network needs an HTTP or SOCKS5 proxy to reach Google; leave blank for direct connections.

3. **Sign In to Google Photos (`oauth_token`)**
   - Open **Settings › Google Account**:
     1. Visit `https://accounts.google.com/EmbeddedSetup`, sign in, and click **Agree**;
     2. Open DevTools (`F12` / Mac `⌘⌥I`) → **Application** → **Cookies** → `https://accounts.google.com`;
     3. Copy `oauth_token` (typically starts with `oauth2_4/`, or paste the full `androidId=…&Email=…&Token=…` string), paste it into Settings, and click **Sign In**.
   - One Google account is active at a time; you can configure **Auto-Refresh Cloud Index** (`Manual only` by default, or `1 / 6 / 12 / 24 hours`) on the same card.

4. **Connect Synology Photos (Optional Enhancement)**
   - To unlock **Match NAS Albums**, **30s API change detection**, or **fast HEIC thumbnails**, open **Settings › Synology Photos**, enable **Enable Synology Photos**, and enter your NAS URL (e.g. `http://192.168.1.10:5000`), account, and password; if 2FA is enabled, fill in the 6-digit OTP (auto-cleared after sign-in), then click **Sign In**. Credentials lock automatically once signed in (click **Sign Out** to modify). Note that **Synology albums** refer to virtual albums inside Synology Photos (not disk folders) and are only displayed when Synology Photos is enabled.
   - Auto-detection intervals are configured under **Settings › Local Library**: without Synology credentials, local directory walks run at `≥ 5m`; with Synology configured, lightweight API checks support down to `30s`.

5. **Run Initial Indexing & Bidirectional Reconciliation**
   - Go to **Overview** and click **Refresh Index**.
   - The backend concurrently scans mounted NAS folders + computes SHA-1 hashes, pulls the Google Photos cloud index, and reconciles both sides (`Backed up`, `Pending upload`, `Cloud only`, `Local duplicates`). Both progress bars expose independent **Cancel** buttons, and tab navigation stays responsive throughout indexing.
   - Once both sides finish indexing and hashing, **Queue & Diff** unlocks and transfers are ready.

### 2. Daily Usage Guide

#### 1. Uploading to Google Photos (Upload Tab)
- **Just click "Start Upload"**: If indexes are out of date, they refresh automatically before uploading starts. You only need to click **Refresh Index** manually when the queue is empty, on first setup, or to preview changes without uploading.
- **Folder Scope**: Pick which mounted folders to back up. `FromGoogle` (downloaded files) is **unchecked by default** to avoid re-uploading cloud photos.
- **Album Mode**: Choose **Root Library**, **Single Album**, or **Match NAS Albums** (requires Synology Photos).
- **Concurrency & Filters**: Defaults to **16 threads** (`1–16`), with toggles for **Include Videos**, **Live Photo** (unmatched members upload as single files), and an overnight **Upload Window** (e.g. `23:00–07:00`).
- **Resume & Auto-Skip Bad Files**: Large uploads resume automatically after drops, pauses, or restarts, and step down concurrency on Google 409 conflicts. Empty or corrupted files rejected by Google move to **Library › Skipped** with a one-click **Restore** button; replacing a fixed file on your NAS re-queues it automatically.
- **Auto Upload & Live Queue**: New photos discovered while uploading or paused are appended to the active queue automatically.

#### 2. Downloading Originals from Google Photos (Download Tab)
- **Just click "Start Download"**: Stale indexes refresh automatically before downloading starts.
- **Filters & Layout**: Filter by **Date Range** and save either **By Year/Month (`2026/01`)** or **Flat Directory**.
- **Resume & Safety**: Interrupted downloads and expired links resume without overwriting existing files, and lock files stay out of your photo folders. Defaults to **16 threads** (`1–16`), auto-stops below **20 GB** free space (`0` disables), and never runs simultaneously with uploads (**upload takes priority**).

#### 3. Live Speed Limits & NAS Drive Hibernation (Settings)
- **Live Speed Limits**: Configure **Upload Speed Limit** and **Download Speed Limit** (`MB/s`, `0` = unlimited, max `500`) under **Settings › Network**. Changes apply **immediately to active transfers** without restarting.
- **HDD Hibernation Tip**: To let mechanical NAS drives spin down, set **Settings › Local Library › Check Interval** to `Manual only` (or `15m`/`30m`) and schedule active transfers within an overnight **Upload / Download Window**.

#### 4. Email Alerts & Log Troubleshooting
- **Email Alerts**: Configure SMTP (SSL `465` or STARTTLS `587`) under **Settings › Email Alerts** and click **Send Test Email** to verify delivery. **Quiet Hours** suppress routine summaries while allowing **critical alerts** (Google auth expiry, low disk space) through immediately.
- **Failures & Logs**: Inspect per-run **Failures** directly from Run History, or open **Settings › Logs** to filter by level (`Info`/`Warning`/`Error`), source module, keyword search, and Run ID, or export/clear logs for debugging.

---

## Synology NAS Compatibility

- **DSM Versions**: Tested on **DSM 7.0 – 7.2+** (Synology Photos Personal Space, 2FA OTP). DSM 6.x and generic Linux hosts can skip Synology credentials and run directly on local disk scans.
- **CPU Architecture**: `amd64` builds target `GOAMD64=v2` (no AVX2 required), running smoothly on Celeron / Ivy Bridge NAS models (DS918+, DS920+, DS220+, DS3622xs+) as well as modern Ryzen units (prebuilt CI images target `linux/amd64`; ARM64 requires supplying a matching `gotohp-cli` binary); resident RAM sits around **48 MB**.
- **Filesystems & Hibernation**: Compatible with Btrfs / EXT4 and SHR / RAID; set **Check Interval** to **Manual only** or combine **Auto Upload** with an **Upload Window** to avoid waking idle drives.

---

## FAQ

1. **How long does web console login stay valid?**
   Sessions use an `HttpOnly` cookie (`gm_session`) valid for **30 days** and persist across container restarts.
2. **Why is `FromGoogle` excluded from upload by default?**
   `FromGoogle` stores photos downloaded from Google Photos. Reconciliation automatically marks files in `FromGoogle` as 100% already on Google (including Google-reencoded items via `_gp_<sha1-or-mediaKey-digest prefix>` / `YYYY/MM` matching, dual-SHA1 `download_ledger` backfill, and even after a DB reset). It remains excluded from upload by default with a confirmation prompt before manual opt-in.
3. **What files must be kept when migrating `data/`?**
   Google credentials live in `data/gotohp/gotohp.config` (`0600`, `enc:v1`); Synology password/OTP, SMTP secret and proxy auth are encrypted in SQLite. Both depend on `data/.secret.key` — always back up and migrate `data/.secret.key` together with the `data/` directory.
4. **How do I perform a clean reset?**
   Use **Settings › Security › Factory Reset Container** in the web UI or `./scripts/init.sh --reset -y` on the host. Neither operation ever modifies or deletes photo files on your NAS disks.
5. **Do I still need to click "Refresh Index" manually?**
   Usually no — clicking **Start Upload / Start Download** refreshes stale indexes automatically. Only click it manually on first setup, when the queue is empty, or to preview changes without transferring.
6. **What is in "Library › Skipped"?**
   Empty or corrupted files that Google Photos rejects. They are skipped automatically so they do not block completion; you can click **Restore** anytime, or replace them with valid files on your NAS to re-upload automatically.
7. **Why does the ring now show 100%?**
   Coverage counts only valid uploadable files (excluding local duplicates, skipped, and ignored), so once all normal photos are backed up it shows **100%**.

---

## Release Notes

### v0.9.1 (2026-12-23)
- Added resume support for both uploads and downloads across drops and restarts.
- Auto-skip empty/corrupted files rejected by Google into **Library › Skipped** with one-click restore.
- Better handling of Google 409 upload conflicts and automatic upload of incomplete Live Photos.
- Coverage percentage excludes duplicates, skipped, and ignored files so completed backups show **100%**.
- Fixed several speed display, progress bar, restart alert, and translation issues.

Full history: [CHANGELOG.md](CHANGELOG.md).

---

## Development & Testing

```bash
cd backend-go
gofmt -l .
go vet ./...
go test -count=1 ./...
go test -race ./internal/alerts ./internal/catalog ./internal/gphotos ./internal/monitor ./internal/transfer ./cmd/server
```

---

## Security & License

- **Security-first defaults**: Web password protection is enabled out of the box; all source photo volumes mount `:ro`; stored secrets are encrypted at rest and redacted from logs.
- Licensed under the [MIT License](LICENSE).
- Powered by these awesome MIT open-source projects:
  - [xob0t/gotohp](https://github.com/xob0t/gotohp)
  - [xob0t/gpmc](https://github.com/xob0t/gpmc)

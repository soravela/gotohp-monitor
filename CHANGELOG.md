# 更新记录 / Changelog

## v0.9.1 — 2026-12-23

### 新增 / Added
- **上传与下载断点续传**：大文件上传和云端下载都支持断点续传，断网、暂停或容器重启后从已传位置继续，不用从头重来。
- **坏图 / 空文件自动跳过**：磁盘损坏被 Google 拒收的文件和 0 字节空文件会自动放进「图库 › 已跳过」，不再反复失败卡住进度；支持一键「恢复待传」，以后在 NAS 换成好文件会自动重新上传。

- **Resume for uploads and downloads**: Large uploads and cloud downloads now resume from where they stopped after network drops, pauses, or container restarts.
- **Auto-skip bad and empty files**: Corrupted files rejected by Google and 0-byte files move to **Library › Skipped** with a reason and one-click **Restore**. Replacing a file with a healthy copy on your NAS re-queues it automatically.

### 优化 / Improved
- **减少上传 409 冲突**：遇到 Google 提交冲突时自动降低并发、错峰重试，Live Photo 自动拆成小批低并发上传。
- **备份进度显示更直观**：概览和目录的百分比扣除本地重复、已跳过、已忽略文件，传完就是 **100%**。
- **实时速度与进度条优化**：上传、下载实时显示当前速率，暂停后速度马上归零；「提交中 / 加入相册」时进度条保持 `100%` 不再闪空。
- **补传不完整的 Live Photo**：以前因配对不全被跳过的 Live Photo 会自动改为单文件补传。

- **Fewer Google 409 conflicts**: Automatic concurrency step-down and jittered retries, with small low-concurrency batches for Live Photos.
- **Clearer backup percentage**: Coverage excludes local duplicates, skipped, and ignored files, so completed backups show **100%**.
- **Smoother speed and progress display**: Live speed resets to zero on pause, and the progress bar stays at `100%` during commit/album stages.
- **Upload incomplete Live Photos**: Previously skipped incomplete Live Photos are now uploaded as single files.

### 修复 / Fixed
- 修复动态调整并发时偶尔漏传或重复拉取的问题。
- 修复持续传输时速度每 10 秒掉一次的问题。
- 修复下载续传时遇到空临时文件或特殊响应头会卡住失败的问题。
- 修复容器重启时下载任务误发「中止」告警邮件，以及暂停重叠计时不准的问题。
- 修复概览待上传数未包含失败项，并补全「已跳过」的英文翻译。

- Fixed an occasional skipped/duplicated batch when concurrency changed mid-run.
- Fixed speed dipping to zero every 10 seconds during sustained transfers.
- Fixed download resume edge cases with empty temporary files and wildcard range responses.
- Fixed false download-stopped emails on container restart and overlapping pause timing.
- Fixed pending upload count excluding failed items, and completed English translations for Skipped entries.

## v0.9.0 — 2026-12-20

- 首个 Go 单二进制版本发布：支持原图上传、Live Photo 配对、16 线程并发上传/下载、双向去重与 `FromGoogle` 防回环、动态上传队列、实时限速、群晖 Photos 联动、中英文/深浅色切换及邮件通知。
- Initial Go single-binary release: original-quality uploads, Live Photo pairing, 16-thread uploads/downloads, bidirectional deduplication with `FromGoogle` anti-loop protection, dynamic upload queue, live speed limits, optional Synology Photos integration, bilingual UI with themes, and email alerts.

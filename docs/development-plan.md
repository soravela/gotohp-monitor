# 开发计划

> 版本：v2.0（2026-12-13），架构改造。**当前有效版本，下面是历史计划。**
> 目标：不再扫描磁盘，以 **Synology Photos 索引**为唯一事实来源上传到 Google 相册（按群晖相册分组），
> 并提供**单向、按需、去重**的 Google → 群晖下载。不做自动双向同步，不做删除同步。

> **实施状态（2026-12-20）**：当前发布版本为 **v0.9 / v0.9.0**（见 Release 与 GHCR）；Phase 1、Phase 2 已全部落地，`pytest` 55 项通过，
> `linux/amd64` 镜像 `ghcr.io/soravela/gotohp-monitor:0.9` 已发布并通过 `/api/health` 冒烟。上传 / 下载功能默认启用、受页面时段与保护阈值约束。部署步骤见 `docs/deployment.md`。

## v2.0 架构改造计划

### 0. 一句话方案

```
Synology Photos (索引)  ──┐
                          ├─→ 本地 SQLite 索引 ─→ 上传队列（按相册分组）─→ gotohp ─→ Google 相册
Google 相册 (云端索引) ──┘                                   ↑
        │                                                    │ 防回环账本（先记账，后落盘）
        └──→ 去重比对 ─→ 按需下载 ─→ /download_target ────────┘
```

### 1. 两条管道

| 管道 | 输入 | 处理 | 输出 |
| --- | --- | --- | --- |
| **上传** | `SYNO.Foto.*` 索引（文件夹树 + 相册 + 原生 Live Photo 配对） | 增量 upsert、按相册生成上传单元 | gotohp 上传到对应 Google 相册 |
| **下载** | Google 云端索引（`media_key` + `sha1` + 文件名 + 拍摄时间 + 相册） | 三级比对去重、过滤、限速 | 落到 `/download_target/YYYY/MM/`，只新增不覆盖 |

### 2. 安全红线（不随计划变化）

1. 永不自动删除、永不移除相册成员：Google 侧、群晖侧都不删。
2. 既有相册 `Moments` / `MobileBackup` / `PhotoLibrary` 永远 `:ro` 挂载。
3. 真实上传仍受 `READ_ONLY=true` / `UPLOAD_ENABLED=false` 双硬闸控制。
4. 新下载受 `DOWNLOAD_ENABLED=false` 控制；只写 `/download_target`（宿主 `Photos/FromGoogle`）。
5. 落地永不覆盖同名文件：冲突时改名 `<stem>_gp_<sha1前6位>.<ext>`。
6. 凭据不落日志、不回传前端（`redact.py`），DSM 密码只存 `secrets` 表。
7. 索引同步不完整（网络中断/取消/API 报错）时**不做删除判定**。

### 3. Phase 1：群晖索引取代磁盘扫描

| 编号 | 内容 | 主要文件 |
| --- | --- | --- |
| **P1-1** | DB v2：`assets` 增 `syno_item_id` / `sha1` / `taken_at` / `syno_cache_key` / `source`；新增 `syno_albums`、`syno_album_items`；迁移前自动备份 | `db.py`、`schema.sql` |
| **P1-2** | `SYNO.API.Auth` 登录（支持 OTP、session 过期自动重登）、`Browse.Folder` / `Browse.Item` 分页、`Browse.Album` 成员、原生 Live Photo 配对、缩略图代理；路径映射到 `/library/<挂载>`，未挂载的目录跳过 | `synofoto.py` |
| **P1-3** | 上传单元按群晖相册分组，`--album <相册名>`；未归相册的照片按设置传到根目录或跳过；扫描器降级为「磁盘模式」备用源 | `catalog.py`、`uploader.py`、`monitor.py` |
| **P1-4** | 设置页「群晖 Photos 连接」卡片（地址/账号/密码/OTP/测试/立即同步）；图库页「按相册 / 按文件夹」切换，相册封面 + 每相册上传进度；上传页简化 | `main.py`、`static/index.html` |
| **P1-5** | 假 DSM 服务器（登录、分页、相册、缩略图）测试；全量 pytest | `tests/fake_synofoto.py`、`tests/test_synofoto.py` |

### 4. Phase 2：云端索引 + 去重下载

| 编号 | 内容 | 主要文件 |
| --- | --- | --- |
| **P2-1** | 云端索引接入：`REMOTE_INDEX_FILE`（Takeout/导出的 JSON，离线可用）与 `GPMC_COMMAND`（`gpmc list --json` 外部命令）两个提供方，运行时探测可用性 | `gphotos_remote.py` |
| **P2-2** | DB v3：`remote_assets`（`media_key` 主键、`sha1`、`filename`、`taken_at`、`download_status`…）、`download_runs`、`download_items`、`download_ledger` | `db.py`、`schema.sql` |
| **P2-3** | 三级比对：① SHA-1 精确 → `remote_duplicate` + 回填 `media_key`；② 文件名 + 拍摄时间 ±2s → `probable_dup`；③ 未命中 → `pending` | `gphotos_remote.py` |
| **P2-4** | 下载器：模拟模式（不联网不落盘）、年份/相册过滤、暂停/恢复/中止/重试/忽略、限速与 ETA、时间窗；临时目录校验大小+SHA-1 → **先写账本** → 原子移动到 `YYYY/MM/` → 恢复时间戳 → 轻量同步 | `downloader.py` |
| **P2-5** | 「云端下载」页：云端总数 / 已匹配 / 待下载 / 疑似重复、刷新索引、模拟、开始、过滤、疑似重复的逐条确认 | `main.py`、`static/index.html` |
| **P2-6** | 假云端索引测试：精确去重、弱匹配、Live Photo 成对下载、不覆盖、**防回环闭环**（下载+同步后上传队列仍为 0） | `tests/test_download.py` |

### 5. 部署演进

```yaml
# deploy/compose.yaml 新增
environment:
  DOWNLOAD_ENABLED: "false"
  DOWNLOAD_DIR: "/download_target"
volumes:
  - /volume3/homes/<user>/Photos/FromGoogle:/download_target:rw   # 唯一可写
  - /volume3/homes/<user>/Photos/FromGoogle:/library/FromGoogle:ro # 让下载结果有合法 rel
```

### 6. 验收标准

1. 只配群晖账号即可完成索引同步；28k 项首轮同步可中断、可续跑。
2. 每个群晖相册在 Google 侧生成同名相册；Live Photo 成对上传。
3. 云端索引刷新后，已在本地的照片自动判为「已在本地」，不会重复下载。
4. 下载的每个文件都写账本；下一轮同步后上传队列**不增加**。
5. 任何路径下都不存在覆盖写、删除、移动既有文件的代码路径。
6. `pytest` 全绿；`linux/amd64` 镜像可构建、`/api/health` 正常。

> 下面 v3 / v2 / v1 内容为历史记录，保留备查。

---

> 版本：v3（2026-12-13）。在 v2 基础上按 NAS 实地调研（见 nas-survey.md）修订，并进入“框架先行”阶段。

## v3 变化与当前阶段

**当前阶段目标**：把整个程序框架、页面、Docker 部署做完，部署到群晖；**不上传照片、不登录 Google、不挂载 gotohp 凭据**。上传具体哪些文件夹属于配置项，后面再定。

| 项 | v3 决定 |
|---|---|
| 路径 | 相册 `/volume3/homes/<user>/Photos`，项目目录 `/volume3/docker/gotohp-monitor`，端口 8300 |
| gotohp | 沿用 NAS 上补丁版 gotohp-cli（`--events-jsonl`、`plan`）；适配层按它的事件格式解析，官方 v0.11 作为备选。本阶段不进镜像 |
| 安全闸 | `READ_ONLY=true` + `UPLOAD_ENABLED=false`。编排器只允许“模拟/空跑”，真实上传在接口层被拒绝 |
| ledger | 直接解析 gotohp 现有 ledger（items 字典），success→已上传，new→待上传，skipped/superseded 保留 |
| 告警 | Bark + 邮件，默认 `NOTIFY_ENABLED=false`，只记录不投递 |
| 运行身份 | 容器 `user: 1026:100`，`init: true`，带 HEALTHCHECK |

### 已完成（框架阶段）
- 扫描器（增量、哈希、忽略规则、消失/恢复检测）、Live Photo 配对（gotohp 记录 + 文件名）
- 本地去重、远端已有识别（ledger / remote-duplicate）
- 上传编排器：状态机（空闲/运行/暂停中/暂停/中止中/中止/完成/中断），软暂停/立即暂停/恢复/中止/续传，批次与两级并发，运行中调线程，限流退避
- 告警引擎 + Bark/SMTP 客户端、运行时设置、Google 账号与目标相册配置（只存配置）
- 前端：概览、文件、文件夹、Live Photo、上传控制台、告警、Google 账号、设置、系统
- 28 个自动化测试

### 下一阶段（等用户指令）
1. 确定要上传的文件夹，写进设置
2. 挂载补丁版 gotohp 和凭据（只读），先跑 dry_run 校验命令
3. 小批量真实上传灰度，然后停用旧 DSM 任务、切换到本项目
4. 配置 Bark key 和 SMTP，打开告警投递

> 下面是 v2 原文，作为后续里程碑参考。
> 已确认：黑群晖 DSM 7.2 x86_64；相册几百 GB；原始画质；告警用 Bark 官方服务器 + 邮件；上传以 gotohp 为核心；需要多线程上传，支持暂停、恢复、中止。
> 待定：静默时段、每日摘要时间（上线后可在页面里改，不阻塞开发）。

## 0. 相比 v1 的变化

| 项 | v1 | v2 |
| --- | --- | --- |
| 上传执行 | A/B/C 三选一 | 定为：本项目做编排，gotohp-cli 做实际上传（原方案 B） |
| 上传控制 | 只有队列和重试 | 新增运行状态机：开始、暂停（软/立即）、恢复、中止，线程数可在运行中调整 |
| 远端已有识别 | 以 Google Takeout 为主 | 以 gotohp 上传时的哈希跳过为主，Takeout 降为可选 |
| 弱匹配（疑似已有） | P0 | 原始画质下字节哈希能对上，降为 P2 兜底 |
| 告警 | 仅 Bark | Bark + 邮件，按级别分流，互为备份 |
| 部署 | 依赖 SSH | 全部走 DSM 网页（File Station + Container Manager），SSH 仅可选 |
| 部署形态 | 只有监控服务在容器里 | 监控、扫描、编排、告警和 gotohp-cli 全部运行在 Docker 容器内；宿主机只保留一个健康检查脚本 |
| 新增里程碑 | — | M1.5：gotohp 能力验证，结论决定 M5 细节 |
| 修改过的文件 | 自动重传 | 默认进入待确认，原因见 4.7 |

## 1. 已确认前提及其影响

| 项 | 确认值 | 对设计的影响 |
| --- | --- | --- |
| NAS | 黑群晖 DSM 7.2，x86_64 | 镜像构建 `linux/amd64`；不依赖 QuickConnect、Synology 账户等可能在黑群晖上不可用的服务；DSM 升级前先备份引导 |
| 登录方式 | 不配密钥 | 部署与排查都设计成 DSM 网页可完成；需要命令行时用 SSH 密码登录，由你在终端里自己输入，不保存密码 |
| 相册规模 | 几百 GB | 估计 5–15 万个文件。首次全量哈希可能需要数小时，必须可断点续跑、限制 IO、优先夜间执行 |
| 画质 | 原始画质 | Google 保存原文件，字节哈希可直接比对；弱匹配只作兜底 |
| Takeout | 未使用过 | 不作为必需步骤，见第 5 节 |
| 告警 | Bark 官方服务器 + 邮件 | 见第 6 节 |
| 上传核心 | gotohp | 本项目不自研上传协议，只调用 gotohp-cli |
| 上传控制 | 多线程、暂停、恢复、中止 | 见第 4 节 |

## 2. gotohp 能力调研

### 2.1 公开资料可确认的

来源：gotohp 的 README 和 Releases 页面，以及同作者的 gpmc 文档，均为 2026-12 查阅。

- 命令：`gotohp-cli upload <路径> --recursive --threads N`。
- `--account <邮箱>` 选择已保存的账号，`--config <文件>` 指定配置文件。
- `--exclude`：递归时跳过指定目录（v0.8 起）。
- `--proxy`、`--saver`（节省空间画质）、`--use-quota`（计入存储配额）。
- v0.11.0（2026-09-14）：CLI 改为无状态，只从配置文件读凭据，其余行为全部由参数决定；上传失败时返回非零退出码。
- 支持 Apple Live Photo：照片和视频成对识别，作为一个 Live Photo 上传。
- 会跳过账号中已存在的文件；gpmc 文档说明这是基于哈希判断的。
- `gotohp-cli creds add / set` 管理凭据。

### 2.2 必须实测的（M1.5）

| # | 问题 | 影响 |
| --- | --- | --- |
| Q1 | NAS 上装的版本，是否需要升级到 v0.11 及以上 | 参数与退出码行为 |
| Q2 | 能否一次传入多个文件路径 | 批次构建方式 |
| Q3 | 是否跟随符号链接 | 能否用临时目录组批 |
| Q4 | 标准输出能否逐文件区分：上传成功、已存在跳过、失败；有没有 JSON 输出 | 结果回写的精度 |
| Q5 | 是否输出远端 media key | 能否记录远端 ID |
| Q6 | Live Photo 配对规则（同目录同名？大小写？） | 批次里如何放置配对文件 |
| Q7 | 收到 SIGINT/SIGTERM 时是否优雅退出，正在传的文件怎样处理 | 暂停、中止的实现 |
| Q8 | 运行中会不会写回配置文件（例如刷新 token） | 凭据目录挂载为只读还是读写 |
| Q9 | 有无限速参数、有无只检查不上传的模式 | 限速方案、上传前能否预知“Google 已有” |
| Q10 | 部分成功、部分失败时的退出码 | 批次失败处理 |
| Q11 | 现有 `gotohp-upload.sh` 用了哪些参数（是否 `--use-quota`、线程数、账号） | 接管后保持行为一致 |

验证用一个测试 Google 账号进行，避免往主相册传测试文件。

## 3. 总体架构

```text
相册目录（只读挂载）
   │ 扫描：忽略系统文件 → 稳定性检测 → size/mtime/inode 判定 → 哈希
   ▼
SQLite 台账 ──► 上传候选（新增 / 已确认的修改 / 重试）
   ▲                    │
   │                    ▼
   │          上传编排器：队列、批次、调度、运行状态机
   │                    │ 每批启动一个子进程
   │                    ▼
   │          gotohp-cli upload ... --threads N
   │                    │ 解析输出与退出码
   └──── 回写：已上传 / Google 已有 / 失败（分类）
                        │
                        ▼
              告警引擎 ──► Bark / 邮件
```

- gotohp-cli 打进镜像（`linux/amd64`，固定版本并校验 SHA-256），由容器内的编排器调用；不依赖宿主机上的 gotohp。版本升级需要先过 M1.5 的契约测试。
- 凭据：挂载 NAS 上现有的 gotohp 配置文件，读写方式按 Q8 的结果决定。
- 现有 DSM 计划任务 `gotohp-upload.sh`：编排器接管前停用（不删除），其历史台账只读导入。

## 4. 上传编排设计

### 4.1 执行模型：小批次调用

| 方式 | 做法 | 优点 | 缺点 |
| --- | --- | --- | --- |
| 整目录一次调用 | `upload /media --recursive` | 最简单 | 无法只传增量；每次都要让 gotohp 重新处理全库；暂停只能杀进程；逐文件状态不清楚 |
| 单文件调用 | 每个文件起一个进程，编排器自己控制并发 | 状态最精确 | 10 万级文件意味着 10 万次进程启动和鉴权，开销大，可能触发频控 |
| **小批次（推荐）** | 每批 20–50 个文件、不超过 2 GB；Live Photo 成对放在同一批；用 `/work/staging/<批次号>/` 下的符号链接组成临时目录，调用一次 gotohp-cli | 只传增量；进程数可控；暂停、中止以批为单位 | 依赖 Q3；不支持符号链接时改为多路径参数（Q2），两者都不支持则退回单文件调用 |

**两级并发**：gotohp 的 `--threads`（批内并发，默认 3）× 编排器同时运行的批数（默认 1）。总并发上限 8，页面可调，下一批生效。

### 4.2 运行状态机

状态：`idle`（空闲）、`running`（运行中）、`pausing`（暂停中）、`paused`（已暂停）、`stopping`（中止中）、`stopped`（已中止）、`completed`（已完成）。

| 操作 | 当前状态 | 结果状态 | 行为 |
| --- | --- | --- | --- |
| 开始 | idle / stopped / completed | running | 冻结本次候选清单，生成任务 |
| 暂停（软） | running | pausing → paused | 不再派发新批，等进行中的批完成 |
| 立即暂停 | running | pausing → paused | 终止进行中的批，其中未确认的文件回到队列 |
| 恢复 | paused | running | 从队列继续，不重新生成清单；可选先做一次增量扫描 |
| 中止 | running / paused | stopping → stopped | 终止进行中的批；本次剩余任务标记为已取消，资产回到 `pending`（不算失败）；清理临时目录 |
| 调整线程数 | running / paused | 不变 | 下一批生效 |
| 致命错误 | running | paused（自动） | 认证失效、媒体目录不可读、磁盘满时自动暂停并发紧急告警，不会反复失败 |
| 容器重启 | 任意 | paused | 进行中的批回到队列，不自动继续，除非开启 `AUTO_RESUME` |

终止进程的方式：先对进程组发 SIGTERM，30 秒后仍未退出再发 SIGKILL。不采用 SIGSTOP 冻结进程，因为冻结会造成网络超时、上传会话失效。gotohp 自身会按哈希跳过已存在的文件，所以被打断的批重跑不会产生重复。

### 4.3 数据结构（迁移 `006_upload_orchestrator.sql`）

- `upload_runs`：`id`、`account_id`、`status`、`threads`、`parallel_batches`、`total`、`uploaded`、`skipped_existing`、`failed`、`cancelled`、`bytes_done`、`triggered_by`（manual / schedule）、`started_at`、`finished_at`。
- `upload_batches`：`id`、`run_id`、`status`、`file_count`、`bytes`、`pid`、`exit_code`、`started_at`、`finished_at`、`output_tail`（限长，去除路径）。
- `jobs` 扩展：`run_id`、`batch_id`、`idempotency_key`（账号 + 内容哈希 + 大小）、`status`（queued / running / uploaded / skipped_existing / failed / failed_permanent / cancelled）、`attempt`、`next_run_at`、`error_class`。
- 同一账号下同一哈希已经 `uploaded` 或 `skipped_existing` 的，不再入队。
- 装批前复核文件：size 或 mtime 变了就移出本批，交回扫描器处理。

### 4.4 结果解析

| gotohp 结果 | 台账回写 |
| --- | --- |
| 上传成功 | `uploaded`，`remote_presence=confirmed`，`source=upload_receipt`，有 media key 时记录 |
| 已存在、跳过 | `remote_duplicate`，`remote_presence=confirmed`，`source=gotohp_skip` |
| 失败 | `failed`，按 4.5 分类 |

如果 Q4 证明 gotohp 不能逐文件输出：退出码为 0 时整批记为 `uploaded_unverified`；非 0 时把批次一分为二重跑，直到定位到失败的文件。

### 4.5 错误分类与重试

| 类别 | 例子 | 处理 |
| --- | --- | --- |
| 临时错误 | 网络中断、超时、5xx | 指数退避：1 分钟起，最长 6 小时，最多 8 次 |
| 频控、配额 | 429、配额不足 | 全局退避 30 分钟，连续 3 次自动暂停并告警 |
| 认证失效 | token 过期、账号被登出 | 立即自动暂停，发紧急告警 |
| 文件问题 | 格式不支持、文件损坏 | 不重试，标记 `failed_permanent`，进入失败清单 |
| 卡死 | 单批 15 分钟没有任何输出 | 终止该批，按临时错误重试 |

### 4.6 调度与限速

- 时间窗：例如 01:00–07:00，窗外自动软暂停，窗内自动恢复；手动开始可以不受时间窗限制。
- 自动运行：每隔 N 小时增量扫描一次，有候选时自动开始（可关闭）。
- 限速：gotohp 目前没有已知的限速参数（待 Q9 确认），先用线程数和时间窗控制，必要时在 DSM 的流量控制里限制容器带宽。
- 与旧任务互斥：`upload-status.json` 近 10 分钟有更新时拒绝开始，并提示先停用旧的 DSM 计划任务。

### 4.7 修改过的文件

Google 相册不支持“替换”。本地照片改过 EXIF 或被裁剪后再上传，Google 里会多出一张，旧的不会消失。因此：

- `CHANGED_POLICY=confirm`（默认）：修改过的文件进入“待确认”列表，确认后才上传。
- `upload`：直接作为新照片上传。
- `ignore`：只记录，不上传。
- 只是移动或改名（哈希不变）：保留同一个资产 ID，不上传；即使传了，gotohp 也会按哈希跳过。

### 4.8 上传控制台（页面与接口）

页面：开始、暂停、立即暂停、恢复、中止按钮（中止需二次确认）；线程数和并行批数滑块；当前状态、进行中的批、速度（文件/分钟、MB/s）、预计剩余时间、本次统计、最近错误；历次运行记录。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| `POST` | `/api/upload/runs?confirm=true` | 开始一次运行 |
| `GET` | `/api/upload/runs/current` | 当前运行状态与进度 |
| `POST` | `/api/upload/runs/current/pause?mode=soft\|immediate` | 暂停 |
| `POST` | `/api/upload/runs/current/resume` | 恢复 |
| `POST` | `/api/upload/runs/current/abort?confirm=true` | 中止 |
| `PATCH` | `/api/upload/settings` | 线程数、并行批数、时间窗、自动运行 |
| `GET` | `/api/upload/runs` | 历史运行 |
| `GET` | `/api/upload/runs/{id}/jobs` | 某次运行的逐文件结果 |
| `GET` / `POST` | `/api/upload/changed` | 待确认的修改文件，确认或忽略 |

所有写操作同时要求 `READ_ONLY=false`、`UPLOAD_ENABLED=true`、`confirm=true`，并写入 `events` 审计。

## 5. 远端已有的识别（v2）

数据来源按可靠性排序：

1. gotohp 上传时的哈希跳过回执（主来源）。
2. 旧 gotohp 台账中的成功记录。
3. 本项目自己的上传回执。
4. Google Takeout 导入（可选）。

**Takeout 是什么**：Google 官方的数据导出工具（takeout.google.com）。只勾选“Google 相册”，Google 会把整个相册打包成若干个 zip 供下载，数据量和相册大小相当。

**要不要做**：不必做。gotohp 上传时会自动跳过 Google 里已有的文件，并回写成“Google 已有”。Takeout 的唯一作用是让你在上传之前就看到哪些照片已经在 Google 里。默认不做，Takeout 导入器放到 P2。

上传之前，远端状态显示为“未核对，上传时由 gotohp 判断”。三态规则不变：未核对的照片照常进入候选，不会被当成已有而跳过。

## 6. 告警：Bark + 邮件

### 6.1 Bark

- 服务器：官方 `https://api.day.app`。
- 请求：`POST /push`，JSON 中带 `device_key`；多台设备用 `device_keys` 数组一次推送。
- 字段：`title`、`body`、`group`、`level`、`url`、`icon`、`sound`；可选 `ciphertext` 加密推送。
- `level`：`critical` 无视静音和勿扰（需要在 iOS 里允许 Bark 发送“重要提醒”）；`timeSensitive` 在专注模式下仍显示；`active` 为默认；`passive` 只进通知列表、不亮屏。

### 6.2 邮件

- SMTP 发信，配置 `SMTP_HOST`、`SMTP_PORT`、`SMTP_SECURITY`（ssl / starttls）、`SMTP_USER`、`SMTP_PASSWORD`、`MAIL_FROM`、`MAIL_TO`（可多个）。
- QQ 邮箱、163 邮箱需要用“授权码”而不是登录密码；Gmail 需要“应用专用密码”。
- 邮件同样不含文件名和路径；失败清单只在页面里看，或者从页面导出 CSV。

### 6.3 按级别分流

| 级别 | Bark | 邮件 |
| --- | --- | --- |
| 紧急 | `critical`，立即发 | 立即发 |
| 重要 | `timeSensitive`，立即发 | 立即发 |
| 一般 | `active`，静默时段内推迟 | 不单独发，进摘要 |
| 提示 | 不推 | 进每日摘要 |
| 每日摘要 | 一条简短 `passive` 推送 | 完整邮件：各状态数量、24 小时上传量、失败分类、待确认项 |

一个通道发送失败时用另一个通道补发；两个都失败时，页面顶部显示红色提示。

### 6.4 告警规则

v1 的 A1–A10 保留，新增上传相关规则：

| 规则 | 条件 | 级别 |
| --- | --- | --- |
| U1 运行完成 | 一次上传运行结束，附统计 | 提示（可改为一般） |
| U2 认证失效 | gotohp 鉴权失败，已自动暂停 | 紧急 |
| U3 连续失败 | 连续 3 批失败，已自动暂停 | 重要 |
| U4 运行停滞 | 运行中但 30 分钟没有进展 | 重要 |
| U5 修改待确认 | 有修改过的文件等待确认 | 提示 |
| U6 频控 | 触发全局退避 | 一般 |

### 6.5 页面可改的设置

静默时段、摘要时间、各规则阈值、通道开关、线程数、时间窗、`CHANGED_POLICY` 都存在数据库的 `settings` 表里，在页面修改，不用改 `.env`。`.env` 只放密钥：Bark 设备 Key、SMTP 密码、管理员密码哈希。

静默时段默认不设，摘要时间默认 21:00，等你定了再在页面里改。

### 6.6 监控服务自身宕机

在 DSM 控制面板的“任务计划”里新建“用户定义的脚本”，每 10 分钟执行一次：连续 2 次请求 `/api/health` 失败，就直接用 curl 调 Bark 推送“监控服务无响应”。这个脚本不依赖容器，全程在 DSM 网页里配置。

## 7. Docker 部署

整个项目运行在 DSM Container Manager 里的 Docker 容器中，部署和升级都在 DSM 网页上完成，不需要 SSH。

### 7.1 容器划分

| 容器 | 内容 | 说明 |
| --- | --- | --- |
| `gotohp-monitor` | Web 页面与 API、扫描器、上传编排器、告警引擎、gotohp-cli | 单容器，内部用多个线程/子进程，降低部署复杂度 |

首期只有一个容器。数据库是 SQLite，不需要单独的数据库容器。任务量变大后再考虑把扫描和上传拆成独立的 worker 容器，届时共用 `data` 卷。

### 7.2 镜像内容

- 基础镜像：`python:3.12-slim`（`linux/amd64`）。
- 应用代码与依赖：FastAPI、uvicorn，以及 M4 需要的 pillow-heif、ffprobe（exiftool 视镜像体积决定）。
- `gotohp-cli`：构建时从本项目 Release 下载并校验 `vendor/gotohp-cli.sha256`，放到 `/app/vendor/gotohp-cli`；版本号写在镜像标签和 `/api/health` 里。
- `tini` 作为 PID 1：正确转发 SIGTERM、回收子进程，避免出现僵尸进程，保证暂停和中止能可靠地结束 gotohp 子进程。
- 以非 root 用户运行（UID 1026，GID 100，与 DSM 上的相册属主一致）。
- 镜像内置 `HEALTHCHECK`，请求 `/api/health`。
- 镜像标签用语义化版本（例如 `gotohp-monitor:0.2.0`），不用 `latest`。

### 7.3 目录与挂载

NAS 上的项目目录：

```text
/volume1/docker/gotohp-monitor/
├── compose.yaml
├── .env                 # 只放密钥，权限仅管理员可读
├── images/              # 镜像 tar，用于导入和回滚
├── data/                # monitor.db、backups/、logs/、thumbs/
├── work/                # 状态快照、上传批次临时目录 staging/
└── gotohp-config/       # gotohp 凭据配置文件
```

| 宿主机路径 | 容器路径 | 方式 | 用途 |
| --- | --- | --- | --- |
| 相册根目录（如 `/volume1/photo`） | `/media` | 只读 | 扫描与上传源文件 |
| 旧 gotohp 状态目录 | `/state/gotohp` | 只读 | 阶段 0 监控与旧台账导入 |
| `./data` | `/data` | 读写 | 数据库、备份、日志、缩略图 |
| `./work` | `/work` | 读写 | 快照与批次临时目录 |
| `./gotohp-config` | `/config/gotohp` | 读写或只读（按 Q8） | gotohp 凭据，`--config /config/gotohp/gotohp.config` |

注意：

- 批次临时目录里的符号链接指向 `/media/...`，在容器内能解析；`work` 和 `media` 必须挂在同一个容器里。
- gotohp 凭据从现有配置复制一份到 `gotohp-config/`，容器不直接读写宿主机原配置，避免两边互相影响。
- 文件监听（inotify）对绑定挂载的目录有效；容器内若监听数量不够，自动退回轮询，宿主机参数不用改。

### 7.4 compose 要点

| 配置 | 值 | 原因 |
| --- | --- | --- |
| `platform` | `linux/amd64` | 黑群晖 x86_64 |
| `user` | `"1026:100"` | 非 root，与相册属主一致 |
| `init` | `true` | 与 tini 二选一，保证信号转发 |
| `restart` | `unless-stopped` | 开机自启；重启后上传进入暂停，不自动续传 |
| `stop_grace_period` | `60s` | 给编排器时间先 SIGTERM 结束 gotohp，再退出 |
| `ports` | `8300:8300` | 只在内网访问；外网经 DSM 反向代理 + HTTPS |
| `env_file` | `.env` | 密钥不写进 compose |
| `logging` | `json-file`，`max-size: 10m`，`max-file: 5` | 防止日志占满磁盘 |
| `cpus` / `mem_limit` | 例如 `2` / `1g` | 首次全量哈希时不拖慢 NAS 其他服务 |
| `healthcheck` | 每 60 秒请求 `/api/health` | Container Manager 显示健康状态 |

### 7.5 首次部署

1. 在 Mac 上执行 `docker buildx build --platform linux/amd64 -t gotohp-monitor:<版本> -f backend/Dockerfile .`，再 `docker save` 导出 tar。
2. 用 File Station 建好 7.3 的目录，上传镜像 tar 到 `images/`，上传 `compose.yaml` 和 `.env`。
3. 用 File Station 把现有 gotohp 配置文件复制到 `gotohp-config/`。
4. Container Manager → 映像 → 新增 → 从文件导入，选 `images/` 里的 tar。
5. Container Manager → 项目 → 新增，路径选 `/volume1/docker/gotohp-monitor`，使用现有的 `compose.yaml`，启动。
6. 浏览器打开 `http://NAS地址:8300`，确认页面正常、Container Manager 显示“健康”。
7. 在任务计划里配置 6.6 的外部健康检查脚本。

### 7.6 升级与回滚

- 升级：导入新版本镜像 tar → 修改 `compose.yaml` 里的镜像标签 → 在项目里“构建/重新启动”。启动时自动备份数据库再执行迁移。
- 升级前如有上传在跑，先在页面上软暂停；容器停止时编排器也会先结束 gotohp 子进程。
- 回滚：把镜像标签改回上一个版本，并用 `data/backups/` 中对应的迁移前备份替换 `monitor.db`。
- `images/` 至少保留最近两个版本的 tar。

### 7.7 容器内外的分工

| 事项 | 位置 | 原因 |
| --- | --- | --- |
| 监控、扫描、上传、告警 | 容器内 | 全部打包，便于迁移和回滚 |
| 外部健康检查（6.6） | DSM 任务计划 | 容器或 Docker 本身挂掉时仍能报警 |
| 旧 `gotohp-upload.sh` | DSM 任务计划 | M5 切换时停用，不删除，作为回滚手段 |

需要你在 DSM 网页上帮忙查的信息（M1 前）：

- 控制面板 → 任务计划：现有 gotohp 任务的执行时间和脚本内容（复制给我即可）。
- File Station：gotohp 二进制位置和配置文件 `gotohp.config` 的位置。
- 相册根目录，以及需要排除的子目录。

SSH 可选：控制面板 → 终端机和 SNMP → 启用 SSH，用 DSM 管理员账号和密码登录。之前登录失败，可能是用户名或端口不对。需要时我会给出命令，由你在终端里自己输入密码。

## 8. 里程碑总览

估时按 1 人、每天 4–6 小时有效开发计算，含测试和文档，不含观察期。

| 里程碑 | 内容 | 估时 | 依赖 | 会不会写入数据 |
| --- | --- | --- | --- | --- |
| M0 | 基线加固 | 2 天 | — | 否 |
| M1 | 只读部署（DSM 网页方式）+ 24 小时观察 | 1.5 天 + 1 天观察 | M0 | 否 |
| M1.5 | gotohp 能力验证（测试账号） | 1 天 | M1 | 只写测试账号 |
| M2 | 增量与去重补全 | 4 天 | M0 | 否 |
| M3 | 任务面板、Bark + 邮件告警、页面设置、访问控制 | 6 天 | M0 | 否 |
| M4 | 元数据、资产分组、Live Photo 增强 | 4 天 | M2 | 否 |
| M5 | 上传编排器（多线程、暂停、恢复、中止） | 10.5 天 + 灰度 2 周 | M1.5、M2、M3 | 是（写 Google 端） |
| M6 | 有限双向同步 | 7 天 + 灰度 2–4 周 | M5 | 是 |
| M7 | 高危自动化评估 | 以评估为主 | M6 | 视结论 |

顺序：M0 → M1 → M1.5 → M3 → M2 → M4 → M5 → M6。M1.5 的结论可能改变 M5 的批次方式和结果解析方式。

## 9. M0：基线加固（2 天）

| ID | 任务 | 估时 |
| --- | --- | --- |
| M0-01 | `on_event` 改为 lifespan，消除弃用警告 | 0.25 |
| M0-02 | 迁移前自动备份数据库到 `data/backups/` | 0.25 |
| M0-03 | 迁移测试：空库、旧库升级、重复执行 | 0.25 |
| M0-04 | 启动时集中校验配置，非法值直接报错 | 0.25 |
| M0-05 | JSON 行日志、按大小轮转、日志不含完整路径 | 0.25 |
| M0-06 | 清理 `main.py`，数据库连接改为依赖注入 | 0.25 |
| M0-07 | ruff + pytest 一键检查脚本 | 0.25 |
| M0-08 | `.env.example` 与配置说明表 | 0.25 |

验收：测试全过且无弃用警告；升级旧库前自动产生备份；缺少必填配置时启动失败并给出明确错误。

## 10. M1：只读部署（1.5 天 + 1 天观察）

| ID | 任务 | 估时 |
| --- | --- | --- |
| M1-01 | 收集第 7 节所列 NAS 信息 | 0.25 |
| M1-02 | 构建 `linux/amd64` 镜像并导出 tar | 0.25 |
| M1-03 | 按第 7 节在 DSM 网页上部署 | 0.25 |
| M1-04 | 确认挂载：媒体和 gotohp 状态目录只读，UID 1026:100 可读 | 0.25 |
| M1-05 | 性能基线：首次全量扫描耗时、哈希吞吐、CPU/IO 占用 | 0.25 |
| M1-06 | 页面统计与 gotohp 状态文件抽样比对 | 0.25 |
| M1-07 | 24 小时观察，确认无写入、不影响现有上传任务 | 1 天等待 |

验收：页面可访问；统计与 gotohp 状态一致；24 小时内媒体目录和 gotohp 目录无改动；现有上传照常推进。回滚：在 Container Manager 停止并删除项目即可。

## 11. M1.5：gotohp 能力验证（1 天）

| ID | 任务 | 估时 |
| --- | --- | --- |
| M1.5-01 | 准备测试 Google 账号和测试素材（普通照片、Live Photo、损坏文件、重复文件、长文件名、中文文件名） | 0.25 |
| M1.5-02 | 逐项实测 2.2 节的 Q1–Q11，保存原始输出样本 | 0.5 |
| M1.5-03 | 输出验证报告 `docs/gotohp-capabilities.md`，确定批次方式（符号链接 / 多路径 / 单文件）与解析方案 | 0.25 |

产出的输出样本作为 M5 适配层的契约测试数据；以后升级 gotohp 版本时，先用这些样本回归。

## 12. M2：增量与去重补全（4 天）

迁移 `004_remote_presence.sql`：`assets` 增加 `sha1`、`remote_presence`、`taken_at`、`width`、`height`、`stable_since`；`remote_objects` 增加 `sha1`、`account_id`、`source`、`index_run_id`；新表 `remote_index_runs`。

| ID | 任务 | 估时 |
| --- | --- | --- |
| M2-01 | 一次读取同时计算 SHA-256 和 SHA-1，不增加 IO | 0.5 |
| M2-02 | 文件稳定性检测，写入中的文件标记 `settling`，不进候选 | 0.5 |
| M2-03 | size + mtime + inode 判定；inode 变、哈希不变视为移动 | 0.5 |
| M2-04 | 首次全量哈希：断点续跑、IO 限速（`ionice` / 每秒字节上限）、夜间执行 | 0.75 |
| M2-05 | 旧 gotohp 台账导入 `remote_objects`（`source=gotohp_ledger`） | 0.5 |
| M2-06 | 远端存在性三态计算与页面提示 | 0.5 |
| M2-07 | 修改文件识别与 `CHANGED_POLICY` | 0.5 |
| M2-08 | 上传前预检接口 `POST /api/uploads/precheck` | 0.25 |

P2（不在本期）：Takeout 导入器、弱匹配与人工审核。

验收：写入中的文件不被哈希；重启后首次全量哈希从断点继续；旧台账中已成功的照片不进候选；修改过的文件进入待确认。

## 13. M3：任务面板、告警、设置、访问控制（6 天）

迁移 `005_jobs_alerts.sql`：`job_runs`、`stats_daily`、`alerts`、`notification_log`、`settings`。

| ID | 任务 | 估时 |
| --- | --- | --- |
| M3-01 | `job_runs` 记录扫描、哈希、配对、导入的进度 | 0.5 |
| M3-02 | 任务面板：运行中任务、最近成功时间、耗时、失败原因分布 | 0.75 |
| M3-03 | `stats_daily` 与趋势图 | 0.5 |
| M3-04 | Bark 客户端：多设备、重试（10 秒 / 60 秒 / 300 秒）、可选加密 | 0.5 |
| M3-05 | 邮件客户端：SMTP、SSL/STARTTLS、重试、HTML 摘要模板 | 0.5 |
| M3-06 | 告警引擎：规则评估、去重、冷却、恢复通知、静默时段、通道分流与互为备份 | 1 |
| M3-07 | 每日摘要（Bark 简版 + 邮件完整版） | 0.25 |
| M3-08 | 告警页面：当前告警、历史、推送记录、Bark / 邮件测试按钮 | 0.5 |
| M3-09 | 设置页面：6.5 中的所有设置项 | 0.5 |
| M3-10 | 外部健康检查脚本与 DSM 任务计划配置说明 | 0.25 |
| M3-11 | 访问控制：管理员密码 + 会话 Cookie | 0.5 |
| M3-12 | 清单导出 CSV：未上传、失败、重复、待确认 | 0.25 |

测试：用模拟 HTTP 服务测 Bark，用本地 SMTP 测试服务测邮件；固定时钟测告警状态机；断言推送和邮件正文不含文件名与路径。

验收：两个通道都能收到测试消息；人为制造 A1、A3、A9 能收到告警和恢复通知；冷却期内不重复；关掉 Bark 后紧急告警由邮件补发；停掉容器后 20 分钟内收到“监控服务无响应”。

## 14. M4：元数据、资产分组、Live Photo 增强（4 天）

| ID | 任务 | 估时 |
| --- | --- | --- |
| M4-01 | EXIF：拍摄时间、设备、宽高（HEIC 用 pillow-heif，MOV 用 ffprobe） | 1 |
| M4-02 | Apple ContentIdentifier 读取（评估 exiftool 带来的镜像体积） | 0.75 |
| M4-03 | `asset_groups`：Live Photo、RAW+JPEG、编辑版 `IMG_E1234`、连拍 | 1 |
| M4-04 | Live Photo 匹配优先级：ContentIdentifier > 同名 > 拍摄时间 ±1 秒；低置信度人工确认 | 0.5 |
| M4-05 | 私有缩略图缓存 `data/thumbs`，可关闭 | 0.5 |
| M4-06 | 按拍摄月份统计未上传 | 0.25 |

注意：gotohp 自己也会配对 Live Photo（Q6）。本项目的配对结果用于两件事：组批时保证一对文件进同一批；页面展示并核对 gotohp 是否按一对上传。

验收：抽样 50 组 Live Photo 配对正确率 ≥ 98%；改名后的 Live Photo 仍能配对；RAW+JPEG 不被判为重复。

## 15. M5：上传编排器（10.5 天 + 灰度 2 周）

| ID | 任务 | 估时 |
| --- | --- | --- |
| M5-01 | 迁移 `006_upload_orchestrator.sql`（4.3 节） | 0.5 |
| M5-02 | gotohp 适配层：命令构建、版本检测、输出解析、退出码映射；用 M1.5 的样本做契约测试 | 1.5 |
| M5-03 | 批次构建：按数量和大小装箱、Live Photo 同批、临时目录的创建与清理 | 1 |
| M5-04 | 调度器与 worker：并行批、线程数热调整、时间窗、自动运行 | 1.5 |
| M5-05 | 运行状态机：开始、软暂停、立即暂停、恢复、中止、重启后进入暂停 | 1.5 |
| M5-06 | 进程管理：进程组、SIGTERM → SIGKILL、15 分钟无输出视为卡死 | 0.5 |
| M5-07 | 错误分类、重试、致命错误自动暂停 | 0.75 |
| M5-08 | 修改文件待确认流程 | 0.5 |
| M5-09 | 上传控制台页面与接口（4.8 节） | 1.5 |
| M5-10 | 与旧 DSM 任务互斥检测、切换手册 | 0.5 |
| M5-11 | 上传告警 U1–U6 | 0.25 |
| M5-12 | 灰度手册与测试账号演练 | 0.5 |

测试：用一个假的 gotohp 脚本模拟成功、已存在跳过、失败、卡死、慢速、收到 SIGTERM 等情况；覆盖状态机所有转换；容器重启恢复；中止后无残留进程和临时目录；同一文件不重复入队。

验收：

- 软暂停在当前批完成后停止；立即暂停 30 秒内停止。
- 中止后没有残留的 gotohp 进程，临时目录已清理，资产回到待上传。
- 恢复后不重复上传；线程数调整在下一批生效。
- 容器重启后状态为已暂停，不会自己开始。
- 认证失效时自动暂停，并收到 Bark 和邮件。
- 灰度目录运行 2 周，在 Google 相册抽查无重复、无漏传，Live Photo 成对出现。

切换步骤：

1. 在任务计划里停用 `gotohp-upload.sh`（不删除）。
2. 导入旧台账。
3. 先只对灰度目录开启上传。
4. 稳定后逐步扩大目录范围。
5. 回滚：停止编排器，重新启用原 DSM 任务。

## 16. M6：有限双向同步（7 天 + 灰度 2–4 周）

| ID | 任务 | 估时 |
| --- | --- | --- |
| M6-01 | 三方状态比较：本地当前、上次同步、远端当前 | 1 |
| M6-02 | 差异预览 `POST /api/sync/preview`，只出清单不执行 | 1 |
| M6-03 | 冲突处理页：保留本地 / 保留远端 / 都保留 / 跳过 | 1 |
| M6-04 | 本地删除墓碑，保留 30 天 | 0.75 |
| M6-05 | 本地移动、改名识别，不重新上传 | 0.75 |
| M6-06 | 远端缺失：标记 `missing_remote`，人工决定 | 0.5 |
| M6-07 | 执行接口 `POST /api/sync/apply`，只执行已确认的差异 | 1 |
| M6-08 | 逐项实测 `sync-policy.md` 中的 7 项前置条件（gotohp 能否列出、删除远端资产） | 1 |

注意：gotohp 目前公开的能力以上传为主。M6-08 如果证明它无法列出或删除远端资产，“远端到本地”方向只做只读展示，不做自动同步。

## 17. M7：高危自动化评估

M6 前置条件全部通过并灰度满 4 周后，才评估自动远端删除、自动覆盖和批量双向同步。产出是评估结论，不预设一定实现。

## 18. 横向事项

- 测试：单元、集成、假 gotohp 契约测试、10 万文件性能测试、发布后冒烟脚本（健康检查、摘要、候选、测试推送）。
- 发布：语义化版本，镜像打版本标签，不用 `latest`；发布前自动备份数据库；每个里程碑更新 `CHANGELOG.md`。
- 备份：`monitor.db` 每日备份，保留 7 天日备份和 4 周周备份，备份前后执行 `PRAGMA integrity_check`；每月演练恢复；备份失败触发一般告警。
- 安全：容器非 root（1026:100），只挂必要目录；页面默认只在内网访问，外网必须经 DSM 反向代理 + HTTPS + 登录；密钥只放 `.env`。

## 19. 风险与应对

| 风险 | 影响 | 应对 |
| --- | --- | --- |
| gotohp 使用非官方接口，可能被 Google 改动或限制 | 上传中断，极端情况影响账号 | 固定版本；升级前先在测试账号上回归；频控时全局退避；认证异常立即暂停 |
| gotohp 输出格式随版本变化 | 结果解析出错 | 适配层隔离；契约测试；启动时检测版本，不在白名单内就拒绝上传 |
| 不支持符号链接或多路径 | 小批次方案受阻 | 退回单文件调用，降低并发 |
| 首次全量哈希耗时长、IO 高 | 影响 NAS 其他服务 | 限速、夜间执行、断点续跑 |
| 修改过的文件重传后在 Google 产生重复 | 相册里多出照片 | 默认待确认 |
| 新旧两套上传同时运行 | 重复上传、频控 | 接管前停用旧任务；运行时互斥检测 |
| Bark 或邮件不可达 | 告警丢失 | 两通道互为备份；每周自检；页面提示 |
| 监控服务宕机 | 无人告警 | DSM 任务计划外部健康检查 |
| 黑群晖升级导致系统异常 | 服务中断 | 升级前备份引导和 `monitor.db`；容器配置全部在一个目录里，方便重建 |

## 20. 仍需确认

1. 静默时段、每日摘要时间（可上线后再定）。
2. 发信邮箱用哪家（QQ、163、Gmail……），收件地址。
3. 第 7 节列的 NAS 信息：旧任务的脚本和执行时间、gotohp 和配置文件的位置、相册根目录。
4. 能否准备一个测试用 Google 账号做 M1.5。
5. 灰度目录选哪个。
6. Bark 推送到几台设备。

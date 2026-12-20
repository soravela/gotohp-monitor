# GotoHP Monitor v2.0 · Go 后端重写与极致性能设计文档

| 项 | 值 |
|---|---|
| 版本 | v2.0-draft-1（评审稿） |
| 日期 | 2026-12-15 |
| 状态 | 待评审，通过后进入 Phase 0 |
| 行为基准 | v1.2.0 现网实现（`pipeline-ux-perf-v1.2.md`） |
| 目标硬件 | Synology DS3622xs+（实机实测画像见 §1） |

---

## 0. 摘要

用 **Go** 全量重写 Python/FastAPI 后端：读接口彻底内存化到**亚毫秒**，索引 / 哈希 / 同步推到 NAS 的 **CPU 与磁盘物理极限**，同时 **100% 兼容** 既有 `monitor-v1.db`、`data/.secret.key` 加密格式、`gotohp-cli` 调用方式与全部安全红线，并一次性落地用户实测提出的 **10 项交互需求**。

三个不可动摇的前提：

1. **只读红线不变**：对 `/library/*` 挂载与 Synology Photos API 严格只读；对 Google Photos 只上传、永不删除；`gotohp` 永不带 `-d / --delete`。
2. **数据零迁移**：沿用 `monitor-v1.db` 全部既有表与 `enc:v1:` 加密格式，老数据与备份无缝可用；唯一新增表 `syno_folders`（additive，v1.2.0 遇到会安全忽略）。
3. **随时可回滚**：v2.0 与 v1.2.0 双镜像共存，`compose.yaml` 改 tag 即切换，`data/` 目录不动。

---

## 1. 目标与参考实机硬件画像

### 1.1 硬件 → 设计决策对照

| 组件 | 实测值 | 设计决策 |
|---|---|---|
| CPU | Intel Xeon E3-1265L V2 @ 2.50GHz，4C/8T（Ivy Bridge）；有 `sse4_2 / avx / aes / pclmulqdq / erms`，**无 AVX2、无 SHA-NI** | 编译目标 **`GOAMD64=v2`**（用 v3 会 `SIGILL` 崩溃）；Go `crypto/sha1` 汇编实现 ~500–650 MB/s/核，4–8 worker 聚合 **2.2–2.5 GB/s**，远超磁盘吞吐 → 哈希瓶颈在盘不在 CPU |
| 内核 | Linux 4.4.302+ `x86_64` | **无 io_uring** → `pread` + `posix_fadvise(SEQUENTIAL | NOREUSE)` 显式 syscall，避免污染系统页缓存 |
| 内存 | 11 GiB，可用 9.4 GiB | 全量内存快照（2.3 万本地 + 1.85 万云端条目）仅 ~18–25 MB；容器常驻 RSS **< 45 MB** |
| 文件系统 | `/volume3` = btrfs（`cachedev_0`，SSD 缓存卷），1.7T 总 / 870G 可用 | 哈希按 `(mount, dir, name)` 排序最大化局部性；6–8 并发读饱和 SSD 缓存与 RAID 条带 |
| 平台 API | DSM 7 Synology Photos（`SYNO.Foto.*`） | HTTP/1.1 **24 路长连接复用** + 并行分页 |

### 1.2 性能指标：基线（Python v1.2.0 实测）→ 目标（Go v2.0）

| 指标 | v1.2.0 实测 | v2.0 目标 | 手段 |
|---|---|---|---|
| 读接口 p99（overview/upload/download/status 等） | 数十 ms，偶发卡顿（SQLite 锁 + 全量扫描 + 2s 就绪缓存） | **< 1 ms** | `atomic.Pointer` 内存快照直出，0 SQL（§3.2） |
| 左侧切页 | 清空 DOM 显示「加载中…」阻塞等待 | **0 ms、零阻塞** | 前端状态中心 + 亚毫秒接口（§5.1） |
| 群晖日常增量同步（watch） | 1.7–14.5 s | **< 0.5 s** | `syno_folders` 持久化 + 只取增量（§3.4） |
| 目录爬取（暖） | 冷启动 1,806 个文件夹 ~15–50 s | **< 50 ms** | 目录表持久化，仅按需解析未知 `folder_id` |
| 冷启动目录 + 全部条目元数据 | ~1 分钟（串行爬取后再取条目） | **< 3 s** | 24 连接并行 BFS 与 `Browse.Item.list(limit=5000)` 分页**流水线重叠** |
| Google 云端索引 | 全量重拉 18,496 项 @ 152.8 项/s ≈ 2 min | **增量 < 1 s**；冷拉取 ~10–20 s | 原生 Go protobuf 客户端 + `state_token` 断点（§3.5） |
| SHA1 索引吞吐 | 单线程 ~120–150 MB/s | **2.2–2.5 GB/s（吃满磁盘）** | 8 worker + 4MB 池化缓冲 + fadvise（§3.6） |
| 进度刷新 | 2–5 s 轮询，渲染抖动 | **1 s 平滑** | SSE 实时推送 + 1s 兜底（§4.2） |
| 常驻内存 | ~150–250 MB | **< 45 MB** | 值类型快照整体替换 |
| 镜像体积 | ~250 MB | **~30 MB** | 静态单二进制 + alpine |
| 冷启动 | 数秒 | **< 50 ms** | 无解释器、无框架初始化 |

> 基线数字来自现网实测：1,806 文件夹 HTTP 爬取 ~50 s；22,938 items 5 页 × 5000 仅 2.3 s；gpmc 152.8 项/s；watch 同步（修完后）1.7 s；就绪度缓存 4.5 ms。
> 上传吞吐本身受 `gotohp-cli` 与家宽上行带宽限制，Go 侧重在**调度、状态与内存开销**，不改上传协议（见 §3.8、§8）。

---

## 2. 全量需求清单（10 项，全部落地）

> 来源：用户在 v1.2.0 现网实测中逐条提出（图 1 / 图 2 / 图 3 截图）。每项含需求、后端职责、前端职责、验收标准。

### R1 设置 › Google 账号卡片新增「立即同步 Google 相册索引」
- **需求**：Google 账号卡片内（与群晖卡片的「立即同步索引」对齐）新增立即同步按钮 + 状态行。
- **后端**：复用统一索引刷新状态机（R8）触发远端索引；SSE 推送进度（页/项/秒、ETA）。
- **前端**：卡片内按钮（登录后可用）+ 上次同步时间 / 本次进度条 / 条目数；失败显示错误可重试。
- **验收**：登录态下点击即同步，进度实时可见，完成后「① 群晖图库 / ② Google 云端 / ③ 待传清单」计数即时更新。

### R2 Google 单账号强约束
- **需求**：只允许登录一个 Google 账号；只有退出后才能登录新账号。
- **后端**：`POST /api/account/login` 在已存在账号时返回 `409`；`DELETE /api/account/logout` 清凭据后放行。
- **前端**：已登录时隐藏「登录新账号」入口，仅显示当前账号 + 「退出」；移除多账号切换 UI。
- **验收**：登录第二个账号被前后端同时拒绝；退出后可登录新账号。

### R3 默认值调整
- `syno_watch`（自动检测变动）默认 **开**（开箱即自动增量守护）。
- `include_video`（包含视频）默认 **开**（冷初始化 P0 范围含视频 ~213 GB，进度条 / 速率 / ETA 前置展示，见 R8）。

### R4 上传中锁定相册选项
- **需求**：上传中（含 `running / paused / stopping`）将「相册模式」「相册名」置 `disabled`，防止改到一半导致混入错误相册。
- **后端**：启动上传时对队列做**快照固化**（每条队列单元记录当时的 `album_mode / album / nas_album_id`），运行中改设置只影响下一批；后端同样拒绝运行中变更相册配置（`409`）。
- **前端**：`upload.status ∈ {running, paused, stopping}` 时 `select` 与 `input` 置灰 + 提示「上传中不可更改」。
- **验收**：上传/暂停中无法修改；恢复与新建批次使用新设置。

### R5 全链路 1 秒级实时刷新
- **需求**：群晖索引框、Google 云端索引框、上传、下载、概览全部 **1 s 平滑刷新**，无抖动、无整块闪烁。
- **后端**：SSE `/api/events` 500ms–1s 节流推送（§4.2）。
- **前端**：SSE 订阅 + 断线自动重连 + 1s 兜底轮询；进度条宽度用 CSS transition 平滑，数字用 EWMA 平滑避免跳变。

### R6 概览右上角按钮文案净化
- **需求**：按钮**永远**只显示 `刷新状态`（空闲）/ `刷新中…`（忙），不再把 `计算哈希 22,500` 等内部阶段+计数塞进按钮文字。
- **前端**：阶段详情只出现在下方进度条区域；按钮文案固定两态。

### R7 左侧切页零等待 / 零阻塞
- **需求**：切「概览 / 上传 / 云端下载 / 设置」绝不清空 `#main` 显示「加载中…」等待网络或 DB 锁。
- **后端**：所有读接口走内存快照（<1ms），不存在锁等待。
- **前端**：**stale-while-revalidate**：切页先从内存状态中心瞬时渲染（含旧数据），后台异步校新后原地更新差异字段；骨架屏仅首载出现。
- **验收**：索引/上传运行中反复快速切页，DOM 不清空、无白屏、数据 ≤1s 内更新。

### R8 scope-rehash 并入统一索引刷新状态机（消灭黑盒「核算中…」）
- **需求**：改上传范围、切 `include_video / live_photos` 等引发的补算**就是一次标准索引刷新**，走同一状态机：`running=true`、`phase='sha1'`、实时百分比、字节速率、ETA、可取消——概览/上传/设置三处都显示同一条实时进度条。
- **后端**：单一串行 generation worker（继承 v1.2 修复）：范围变更 → 增量选择变化/新增/未哈希条目 → 走极限哈希流水线 → 重建快照 → 事件广播；期间上传/下载就绪判定持续可用旧快照。
- **验收**：任何范围变更都可看到进度与剩余时间，可取消；不再出现无进度提示。

### R9 下载前查重文案直白化（图 3）
- **旧**：`正在核对本地碰撞项（还有 1225 个候选文件），完成后解锁`
- **新**：`正在核对 N 个疑似重复文件，完成后解锁下载` + 实时哈希进度条（复用 R8 状态机的 P1 阶段展示）。
- **验收**：文案无内部术语；进度条与百分比可见。

### R10 极简苹果风 UI 与工程细节延续
- 延续 v1.2 的极简苹果风文案体系、`--ctl-w: 280px` 像素级表单对齐（图 1 两框输入对齐）。
- 缩略图 3 路并发限流 + 200 MB 磁盘 LRU 缓存 + `304` 协商缓存（保留 `Cache-Control: max-age=86400`）。
- 附加工程项（代用户补充）：SSE 断线重连与切回前台自动恢复；上传/下载速率与 ETA 用 EWMA 平滑；索引变动检测 30 s 防抖合并批量增量；日志环形缓冲（内存 1000 条）供 `/api/logs` 秒查。

---

## 3. Go 后端架构设计

### 3.1 工程结构（单仓库 `backend-go/`）

```
backend-go/
├── go.mod                     # module gotohp-monitor
├── cmd/server/main.go         # flag/env 解析、生命周期（< 50ms 冷启动）
├── internal/
│   ├── config/                # 环境变量与 env 兼容层（沿用 v1 命名）
│   ├── db/                    # modernc.org/sqlite（零 CGO）；读写分离连接池；PRAGMA 调优；migrate（additive）
│   ├── crypto/                # enc:v1: 逐位复刻（HMAC-SHA256 CTR + Encrypt-then-MAC）；.secret.key 加载
│   ├── auth/                  # scrypt 口令校验、会话 cookie（沿用 v1 哈希格式）
│   ├── store/                 # settings/ secrets/ alerts 持久化（读写均经 db）
│   ├── catalog/               # 磁盘扫描、资产表、SHA1 哈希流水线、快照构建
│   ├── synofoto/              # DSM SYNO.Foto 客户端 + syno_folders 缓存 + 增量 watch
│   ├── gphotos/               # 原生 Google Photos 移动端 protobuf 客户端（gpmc 等价物）
│   ├── uploader/              # 队列快照固化 + gotohp-cli 调度（/dev/shm 凭据）
│   ├── downloader/            # 台账防循环 + 原子非覆盖写 + 硬链接守卫
│   ├── monitor/               # 统一索引刷新状态机（generation worker）
│   ├── pipeline/              # P0/P1 对账、上传/下载就绪度
│   ├── thumbs/                # 缩略图 3 路限流 + 200MB LRU 磁盘缓存 + 304
│   ├── alerts/                # 蜂鸣规则（沿用 v1 红线：只读失败、上传失败等）
│   ├── logs/                  # 环形缓冲 + 落盘
│   ├── hub/                   # LiveStateHub：atomic.Pointer 快照 + SSE 广播
│   └── api/                   # net/http 路由（chi 或 std mux），/api/** 全部 JSON
├── static/index.html         # go:embed 单文件前端（v1.2 前端渐进改造，见 §5）
├── Dockerfile                 # 多阶段：golang:1.22-alpine 构建 → alpine 或 distroless
└── go.sum
```

设计总则：**全部状态进一个 `AppState`**（config + db pool + hub + monitor + uploader/downloader 句柄），`main` 里组装、优雅停机（SIGTERM → 停 worker → 关 writer → flush WAL）。

### 3.2 零锁内存快照引擎（读接口 < 1ms 的核心）

```
type CatalogSnapshot struct {          // 不可变值语义，整体原子替换
    Gen            uint64              // 单调递增
    BuiltAt        time.Time
    Local          []LocalAsset         // 2.3 万条，字段与 assets 表对齐
    Remote         []RemoteAsset        // 1.85 万条
    DirStats       map[string]DirStat   // 预聚合目录树统计（tree 接口直出）
    UploadQueue    []UploadUnit         // 快照固化的待传单元（含 album 映射）
    DownloadQueue  []DownloadUnit
    Readiness      Readiness            // P0/P1 就绪度 + 各计数
}

var snap atomic.Pointer[CatalogSnapshot] // hub 持有
```

- 任何重建（索引刷新完成、设置变更、上传/下载状态跃迁）→ 构建新快照 → `snap.Store(&new)`（O(1)，无锁、无 GC 停顿问题：旧快照读者持引用，GC 自然回收）。
- 读接口模式统一：`s := hub.Load(); jsonMarshal(view(s))`，**0 SQL、0 锁、0 计算**，p99 < 1ms。
- 进度类运行时状态（哈希进度、上传速率、页码）不放快照，放 `hub.Live()` 独立小结构，同样原子读写 + SSE 广播。

### 3.3 SQLite 读写分离与内核调优

- 驱动：`modernc.org/sqlite`（纯 Go、零 CGO，macOS 交叉编译 `GOOS=linux GOARCH=amd64 GOAMD64=v2` 2 秒出静态二进制）。
- 双池：
  - **Writer ×1**：`MaxOpenConns(1)` + 异步批量写队列（channel + batcher，500–1000 行/事务）；
  - **Reader ×8**：`file:monitor-v1.db?mode=ro`，WAL 模式下读不阻塞写。
- PRAGMA（打开时执行）：`journal_mode=WAL; synchronous=NORMAL; temp_store=MEMORY; mmap_size=268435456; cache_size=-65536; busy_timeout=10000; foreign_keys=ON`。
- 迁移：启动 `CREATE TABLE IF NOT EXISTS syno_folders(id INTEGER PRIMARY KEY, parent_id INT, rel TEXT, updated_at TEXT)`（additive；其余表结构零改动，老库直接打开）。

### 3.4 群晖索引极限提速（暖 < 50ms / 冷 < 3s）

1. **`syno_folders` 持久化**（本次唯一 schema 变更）：`(id, parent_id, rel, updated_at)`。首次同步后，后续同步**零递归目录爬取**。
2. **增量 items 拉取**：`Browse.Item.list` 5 页 × 5000 拿全部 `(id, filename, filesize, time, indexed_time, folder_id)`；对**未知 `folder_id`** 才按需解析（`Browse.Folder list` 单点查询，通常 0–2 次）。
3. **冷启动流水线**：24 路 keep-alive `http.Transport{MaxConnsPerHost: 24, DisableCompression: true}` 下，目录 BFS 与 items 分页**并行重叠**；未挂载的顶层树（如未挂载的共享）**立即剪枝**不再深挖。
4. **watch 增量**：`SYNO.FotoTeam*` / EMM 事件或 30s 轮询 `Browse.Item.count` + 2s 变动探测（沿用 v1.2 修复的 DSM7 行为：`sort_by='indexed_time'` 被拒 → count + 首页探测 + 缓存 `folder_map`）；有变动才跑增量同步，**< 0.5s**。
5. 30s 防抖合并：变动风暴（批量导入）合并成一次增量刷新，任务不反复重启（对应 R8 状态机同一 generation）。

### 3.5 Google 云端索引原生 Go 化（gpmc 等价物）

- 协议（与 gpmc 一致，实现期对照 vendor 源码逐字段核对）：
  1. `gotohp` 凭据字符串 `aas_et/...` → OAuth 交换 Bearer；
  2. `photosdata-pa.googleapis.com` 移动端 **protobuf** `GetLibraryPage` 分页流；
  3. 缩略图 / 下载 URL 获取端点。
- 性能设计：
  - 冷拉取：HTTP/2（代理可配）多页流水线，**网络协程与批量写库协程并行**（channel 批 500 行/事务），目标 ~10–20s 拉 1.85 万条（vs 2 min）；
  - **增量**：持久化 `state_token` 断点（`remote_sync_state` 表，additive），二次刷新**只拉 delta**，**< 1s**（vs 每次全量 2 min —— 用户痛点 2 的根因）；
  - 保留兼容：`GPMC_COMMAND` 外部命令 / JSON 导入路径作为 fallback（离线导入场景）。
- 每次远端同步完成 → 重建快照 → 「② Google 云端」计数即时更新（R1）。

### 3.6 SHA1 极限哈希流水线（2.2–2.5 GB/s）

```
sorted by (mount, dir, name) → 8 workers（默认 min(8, NumCPU)，env SYNOFOTO_HASH_WORKERS）
  每worker: pread + fadvise(SEQUENTIAL|NOREUSE) + sync.Pool 4MB 对齐缓冲
  crypto/sha1（GOAMD64=v2 汇编，~500–650MB/s/核）
  → buffered channel → batch committer（1000 行/事务单 WAL 写）
```

- fadvise `NOREUSE` 防止 213 GB 冷哈希把系统页缓存（NAS 其他服务依赖）冲掉；
- 顺序访问最大化 btrfs + SSD 缓存局部性；
- 进度：字节级 EWMA 速率 + ETA，进 R5 SSE。

### 3.7 统一索引刷新状态机（R8 核心，全系统只有一个）

```
IDLE → PREP(选目标) → SHA1(可取消, 有进度) → SYNC_SYNO(增量) → SYNC_REMOTE(增量) → RECONCILE → BUILD_SNAPSHOT → IDLE
```

- **单一串行 generation worker**（继承 v1.2 修复教训：触发即合并进当前代，绝不并行两个刷新互相踩）；
- 任何触发源（手动刷新 / watch 检出变动 / scope 变更 / include_video 切换 / R1 按钮）都进**同一队列**同一进度条；
- 运行中触发 = 合并增量到当前代（防抖），不是取消重来（用户明确痛点：「别搞得任务总是重新开始」）；
- 快照重建期间旧快照继续服务读接口（零感知）。

### 3.8 上传 / 下载调度（协议不变，调度与状态升级）

- **上传**：批次启动时**快照固化** `album_mode / album / nas_album_id` 到每个队列单元（R4）；worker 池并发调用 `gotohp-cli`（`/dev/shm` 临时凭据、退出即擦除）；单任务失败指数退避重试；速率 EWMA。
- **下载**：台账 `download_ledger` 防循环 + `<stem>_gp_<sha1[:6]>.<ext>` 原子非覆盖写 + 硬链接守卫，仅落 `download_target`（红线不动）；查重（P1）阶段文案与进度按 R9 展示。
- 上传中（running/paused/stopping）后端 `409` 拒绝相册配置变更（R4 双保险）。

### 3.9 兼容性矩阵（零迁移风险）

| 资产 | 兼容方式 |
|---|---|
| `monitor-v1.db` | 全表原样打开；仅 additive `syno_folders`（v1.2.0 忽略未知表，安全） |
| `data/.secret.key` | `internal/crypto` 逐位复刻 `enc:v1:`（nonce/enc_key/mac_key/keystream/tag 算法见 §3.9.1） |
| Web 口令 | `scrypt$16384$8$1$<salt_hex>$<dk_hex>` 格式校验兼容（`golang.org/x/crypto/scrypt`） |
| `gotohp.config` | 加密凭据读写互通 |
| `gotohp-cli` | 调用方式、`/dev/shm` 凭据、无 `-d` 红线不变 |
| 环境开关 | `READ_ONLY / UPLOAD_ENABLED / DOWNLOAD_ENABLED` 语义不变 |

#### 3.9.1 `enc:v1:` 精确算法（实现须与 Python 逐字节等价，单测互证）

```
blob = base64url( nonce[16] || tag[32] || ct )
enc_key = HMAC-SHA256(key, "enc:"+nonce)
mac_key = HMAC-SHA256(key, "mac:"+nonce)
keystream(i) = HMAC-SHA256(enc_key, uint32_be(i))
tag = HMAC-SHA256(mac_key, "enc:v1:"+nonce+ct)
```

### 3.10 安全红线（照搬 v1，一行不减）

1. `/library/*` 与 `SYNO.Foto.*` **严格只读**：无删除/移动/改名 API 调用；下载只写 `download_target`。
2. Google Photos：只上传，永不删除（`gotohp` 永不带 `-d / --delete`）。
3. `READ_ONLY / UPLOAD_ENABLED / DOWNLOAD_ENABLED` 硬开关语义保留。
4. `download_ledger` 防循环 + 原子非覆盖写：同名冲突生成 `<stem>_gp_<sha1[:6]>.<ext>`，绝不覆盖既有文件。
5. 凭据：内存与 `/dev/shm` 临时文件，进程退出即擦除；日志不落凭据。
6. 全新 `enc:v1:` 实现必须通过与 Python 版生成的密文互解测试（交叉用例）后才可上线。

---

## 4. API 与 SSE 契约

### 4.1 HTTP API（与 v1.2 路径完全兼容，前端可渐进替换）

读接口全部内存直出（<1ms）；写接口走统一状态机。

| 路径 | 方法 | 说明 |
|---|---|---|
| `/api/auth/login /logout` | POST | 口令 + 会话 |
| `/api/overview` | GET | 快照视图（含三步计数） |
| `/api/overview/live` | GET | 轻量活动态（1s 兜底轮询用） |
| `/api/upload` | GET | 上传页视图（队列 + 状态 + 设置） |
| `/api/upload/start /pause /resume /stop` | POST | 控制（start 时快照固化相册） |
| `/api/upload/status` | GET | 运行时进度 |
| `/api/download` / `status` | GET | 下载视图/进度 |
| `/api/download/start /stop` | POST | 控制 |
| `/api/library/tree /files` | GET | 目录树/文件列表（内存 DirStats 直出） |
| `/api/sidebar` | GET | 侧栏统计 |
| `/api/settings` | GET/POST | 设置读写 |
| `/api/settings/switch/{key}` | POST | 单项切换（含 scope-rehash 触发） |
| `/api/synofoto/sync` | POST | 群晖手动同步（进状态机） |
| `/api/gphotos/sync` | POST | **R1**：Google 索引立即同步 |
| `/api/account/login /logout` | POST/DELETE | **R2**：已登录 `login` → `409` |
| `/api/index/refresh` | POST | 手动全量刷新（进状态机，可取消） |
| `/api/index/cancel` | POST | 取消当前刷新 |
| `/api/events` | **SSE** | §4.2 事件流 |
| `/api/logs` | GET | 环形缓冲日志 |
| `/api/alerts` | GET/POST | 蜂鸣规则 |
| `/api/thumb/{...}` | GET | 缩略图（304 + max-age=86400） |

### 4.2 SSE `/api/events`（R5 核心）

事件类型与 500ms–1s 节流：

| event | data 要点 |
|---|---|
| `snapshot` | `gen`、三大计数、readiness（快照重建完成时发） |
| `index` | `phase, done/total（项）, bytesDone/bytesTotal, rate, etaSec, cancelable` |
| `remote` | Google 同步：页码/项数/速率/eta |
| `upload` | `state, unit, done/total, rate, etaSec, fails` |
| `download` | 同上 |
| `watch` | 变动检测结果（已合并防抖后） |
| `alert` | 蜂鸣事件 |

浏览器侧：`EventSource` + `onerror` 自动重连 + 页面 `visibilitychange` 恢复；SSE 不可用时降级 1s 轮询 `/api/overview/live`。

---

## 5. 前端改造（`static/index.html` 渐进升级，无框架重写）

> 原则：沿用现单文件 HTML/JS 结构与苹果风设计语言，只改数据层与交互层，**一次切换后端时前端零感知**（API 契约不变）。

### 5.1 前端状态中心（R7 零阻塞切页的核心）

```
AppStore = {
  snapshot: {...},      // 最近快照（切页瞬时渲染的数据源）
  live: {...},          // 索引/上传/下载实时态（SSE 驱动）
  page: 'overview',     // 当前页
  cache: {overview:…, upload:…, download:…, settings:…}
}
```

- 切页：**立即**从 `AppStore` 渲染（不清空 `#main`、不显示「加载中…」），随后 `fetch` 校新（SWR）原地 diff 更新；
- SSE `onmessage` → 更新 `AppStore.live` → 只重渲染受影响的进度条/计数节点（细粒度 DOM 更新，无整页重绘抖动）；
- 进度条宽度走 CSS `transition: width .9s linear`，速率/ETA 用 EWMA 显示，数字不跳变。

### 5.2 各需求的前端落点对照

| 需求 | 前端改动 |
|---|---|
| R1 | Google 账号卡片加「立即同步 Google 相册索引」按钮 + 上次同步时间行 + 进度行 |
| R2 | 登录后隐藏「登录新账号」，仅「退出」；处理 `409` 提示 |
| R4 | `upload.status` ∈ running/paused/stopping → 相册 select/input `disabled` + 说明文字 |
| R5 | SSE 订阅 + 1s 兜底；所有进度条平滑 |
| R6 | 右上按钮文案固定 `刷新状态` / `刷新中…` 两态 |
| R7 | SWR 状态中心，删掉切页 loading 分支 |
| R8/R9 | 统一进度条组件（phase/百分比/速率/ETA/取消），scope-rehash 与查重共用 |
| R10 | 保留苹果风、`--ctl-w` 对齐、缩略图参数 |

---

## 6. 测试与验证策略

1. **单元测试**（Go `testing`）：
   - `crypto`：`enc:v1:` 与 Python 生成样本互解（交叉向量）；`scrypt` 哈希校验兼容；
   - `db`：additive 迁移在 v1.2 老库副本上幂等；
   - `pipeline`：对账（P0/P1）纯函数表驱动测试；防循环台账、非覆盖命名；
   - `synofoto/gphotos`：DSM7 `sort_by` 被拒回退路径；增量合并逻辑。
2. **双端对比验证**（关键，防回归）：
   - 本地把 v1.2 Python 与 v2.0 Go 各起一份，指向**同一只读 `monitor-v1.db` 副本**，对比 `/api/overview` 三大计数、队列长度、readiness 完全一致后才上 NAS；
   - SSE 序列化输出 JSON 与轮询 JSON 做 schema 快照测试。
3. **实机基准**（DS3622xs+）：冷启动 <50ms、读接口 p99 <1ms、暖目录 <50ms、冷目录+条目 <3s、增量 watch <0.5s、SHA1 聚合 ≥2 GB/s（`/usr/bin/time -v` + 自埋点）；指标写进 `docs/bench-v2.md`。
4. **安全回归**：只读红线用例（模拟目录含写请求路径 → 必须失败）、下载非覆盖冲突用例、凭据不落日志 grep 检查。

---

## 7. 构建与部署

```
# 交叉编译（macOS → NAS）
GOOS=linux GOARCH=amd64 GOAMD64=v2 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o gotohp-monitor ./cmd/server
```

Dockerfile（多阶段）：

```dockerfile
FROM golang:1.22-alpine AS build
COPY backend-go/ /src/
WORKDIR /src
RUN GOOS=linux GOARCH=amd64 GOAMD64=v2 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/gotohp-monitor ./cmd/server

FROM alpine:3.20
COPY --from=build /out/gotohp-monitor /app/gotohp-monitor
COPY --from=build /src/static /app/static
COPY vendor/gotohp-cli /app/vendor/gotohp-cli
ENV GOTOHP_CLI=/app/vendor/gotohp-cli ...
EXPOSE 8300
ENTRYPOINT ["/app/gotohp-monitor"]
```

- 镜像 ~30 MB（vs ~250 MB）；vendor 二进制随镜像分发（与 v1 同路径约定）；
- NAS 部署：当前发布版本为 `ghcr.io/soravela/gotohp-monitor:0.9`（同时提供 `0.9.0` / `latest` tag），`compose.yaml` 改 `image:` 一行即可切换版本，`data/` 目录零改动。

---

## 8. 风险与缓解

| 风险 | 缓解 |
|---|---|
| `modernc.org/sqlite` 长事务/并发行为差异 | 双池隔离 + 读写事务全部走自己的封装；老库只读副本跑全量回归 |
| `enc:v1:` 复刻出现比特不等价 | 交叉向量单测（Python 生成 ↔ Go 解密，反向亦然）作为上线门槛 |
| gpmc 协议字段对不齐 | 实现期逐字段对照 vendor 源码/抓包；保留 `GPMC_COMMAND` 外部命令 fallback，随时可切回 |
| DSM API 行为差异（如 `sort_by` 拒绝） | 沿用 v1.2 已踩坑修复的回退链；DSM 探测用例固化 |
| SSE 在反代/长连接下的兼容 | 1s 兜底轮询天然降级；SSE 失败不影响功能 |
| 上传吞吐未达预期 | 上行带宽是物理上限；Go 侧重调度与状态，双跑期对比调参 |

---

## 9. 实施路线图

| Phase | 内容 | 出口标准 |
|---|---|---|
| **P0 骨架**（0.5d） | Go 工程骨架、config/db/crypto/auth 兼容层、静态服务、健康检查 | 老库 + 老 `.secret.key` 打开成功；`enc:v1`/scrypt 交叉单测绿 |
| **P1 索引引擎**（1.5d） | catalog 扫描 + SHA1 极限流水线 + `syno_folders` + 增量 watch + 快照/内存引擎 + SSE hub | 本地数据集基准达标（暖 <50ms、SHA1 ≥2GB/s、读接口 <1ms）；双端对比计数一致 |
| **P2 同步与对账**（1d） | 原生 gphotos 客户端（含 `state_token` 增量）、P0/P1 对账、readiness、alerts/logs | Google 增量 <1s、冷拉取对比测试；下载查重文案+进度（R9） |
| **P3 上传/下载**（1d） | uploader 队列快照 + gotohp 调度、downloader 台账红线、状态机 409 | R4 锁定生效；下载非覆盖/防循环用例全绿 |
| **P4 前端与 UX 十项**（1d） | R1–R10 前端全部落地 + SSE 客户端 + SWR 状态中心 | 切页零白屏、1s 平滑进度、按钮文案、文案审计全过 |
| **P5 双跑验证与上 NAS**（0.5d） | 双端对比、实机基准、镜像 2.0.0 部署、用户验收 | 用户现网验收通过；`docs/bench-v2.md` 归档 |

总计约 5.5 人日；每 Phase 结束都有可运行、可验证的产物。

---

## 10. 待用户确认的点

1. **gphotos 增量断点**新增表 `remote_sync_state`（additive）是否接受？（不接受则退化为 JSON 文件，同样 additive）
2. 镜像基底选 `alpine:3.20`（有 shell，调试方便）还是 `distroless/static`（更小更安全）？默认按 alpine。
3. SSE 节流间隔默认 **1s**（可配 500ms），是否按 1s？
4. 前端是否在本次一并切到 SSE（推荐：是，R5/R7 依赖它）？

> 以上如无异议，回复「按推荐执行」即可进入 Phase 0。

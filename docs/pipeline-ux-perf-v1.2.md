# GotoHP Monitor v1.2 开发设计文档：三步索引百倍提速、对账就绪门禁与体验重构

> 版本：v1.2 正式定稿（2026-12-15 已评审确认） · 状态：规格与默认参数已冻结，可按 Phase A → D 直接实施
> 范围：后端索引/哈希/防抖调度（`synofoto.py`、`gphotos_remote.py`、`monitor.py`、`uploader.py`、`downloader.py`）与前端 SPA（`index.html`）

## 1. 背景与 NAS 实测瓶颈诊断

在当前 NAS 容器（`2026-12-15` 在库实测）对真实图库与数据库采样，得到以下核心基线数据，作为本版所有性能优化与流程改造的直接依据：

| 维度 | 实测数据 | 说明与隐患 |
|---|---|---|
| 本地有效资产总量 | `22,938` 个文件 / `213.26 GB` | 分布在 `1,806` 个子目录，全部存在 `assets` 表 |
| 资产类型与容量分布 | 照片 `20,026` 个（`44.10 GB`）<br>RAW `431` 个（`18.47 GB`）<br>**视频 `2,481` 个（`150.69 GB`）** | 默认 `include_video=False` 时仅上传照片、RAW 与极小的 Live Photo 短视频（合计 `62.60 GB`）；**占比 `70.7%` 的 `150.69 GB` 独立大视频默认根本不上传** |
| Google 云端索引 | `remote_assets` 共 `18,496` 项 | 精确 SHA1 命中 `13,208` 项，待下载 `5,296` 项 |
| 首轮群晖索引总耗时 | **`715.0 秒`（约 12 分钟）** | 单次遍历目录 + `22,938` 次单线程读盘计算 SHA1 |
| Google 压缩与改名真相 | SHA1 命中的 `13,208` 项中：<br>仅 `7,131` 项 `assets.size == remote_assets.size`<br>`13,203` 项同名（5 项改过名） | 因 Google 相册「省空间」模式会重压缩照片导致云端 `size_bytes` 改变，而 `dedup_key` 仍保留原图 SHA1；**故上传范围内的照片必须算真实 SHA1 才能 100% 识别改名或压缩过的云端已有照片** |

### 当前卡慢与体验割裂的 4 大根因

1. **群晖 API 逐目录 N+1 请求**（[synofoto.py](backend/app/synofoto.py#L541-L555)）：先遍历 `1,806` 个子目录，再逐个调用 `Browse.Item.list(folder_id=...)`（`PAGE=100`），产生近 `2,000` 次 HTTP 往返。实测当前 DSM 7 的全局 `Browse.Item.list`（不传 `folder_id`）支持 `limit=5000` 且自带 `folder_id` 与 `indexed_time`，**5 次请求（约 1 秒）即可拉完全库 22,938 条记录**。
2. **无差别全量单线程 SHA1 + 高频刷盘**（[synofoto.py](backend/app/synofoto.py#L734-L760)）：单线程 `1 MB` 缓冲对全部 `213.26 GB`（含默认不传的 `150.69 GB` 独立视频）算 SHA1，且每 `20` 个文件执行一次 `connection.commit()`（共 `1,147` 次 WAL `fsync` 落盘，并伴随高频索引读盘冲突）。
3. **三步割裂与重复拉取云端索引**（[uploader.py](backend/app/uploader.py#L349-L373)）：用户需要先手动「同步群晖」、再点「刷新云端」，点「开始上传」后 `_pre_sync_remote` 仍无条件重拉一次全量 `gpmc` 索引；同时在三步核算完成前，上传/下载按钮未加就绪门禁。
4. **前端高频整块 DOM 重建 + 连接池阻塞 + 表单未对齐**（[index.html](backend/app/static/index.html#L98)、[index.html](backend/app/static/index.html#L312-L328)）：15 秒强制整页 `viewOverview` 重刷、缩略图占满 HTTP/1.1 并发连接导致按钮点击假死、进度条主文本只显示已耗时而非剩余时间、设置页散落定宽与裸 `<input>` 造成左侧错位。

> [!IMPORTANT]
> 本版不修改上传引擎 `gotohp` 的防重复与安全红线：已上传（`uploaded`）、防回环账本（`download_ledger`）及只写 `/download_target` 永不覆盖等安全约束 100% 保留。

---

## 2. 模块一：三步索引与双向对账「百倍提速」架构

将原先「先长串行扫群晖 → 再手动拉云端 → 点上传又拉一遍云端」改造成**并行双源拉取 + 增量快速通道 + 两级按需哈希 + 新鲜度缓存**：

```mermaid
flowchart LR
  Start(["触发同步与对账"]) --> P1["Step 1 并行: 群晖元数据\n全局 limit=5000 / 增量 indexed_time"]
  Start --> P2["Step 2 并行: Google 云端索引\ngpmc.update_cache() (含 5 分钟新鲜度缓存)"]
  P1 --> H1["两级按需 SHA1\nP0 上传作用域集 / P1 碰撞或待下交集"]
  H1 --> R["Step 3 双向 SQL 对账\nreconcile() + dedupe() (< 50ms)"]
  P2 --> R
  R --> Gate["计算 readiness 门禁\n解锁精确待上传 / 待下载清单"]
```

### 2.1 群晖元数据层：近 2,000 次请求压缩为 1~5 次（日常增量提速 50~100 倍）

1. **全局单列表拉取（`Browse.Item.list` 全局模式）**
   - 先用并发翻页拉取目录树构造内存字典 `folder_map: {folder_id: rel}`（`Browse.Folder.list` 不传 `id` 或提高分页至 `limit=1000`）。
   - 调用全局 `Browse.Item.list`（自动探测版本 `4 -> 2 -> 1`，`limit=5000`，携带 `additional=["thumbnail"]`）：按每页 5,000 条直接拉平所有文件，通过每条返回的 `folder_id` 在内存中 `O(1)` 映射出 `rel` 并过滤未挂载目录。
   - **兼容降级**：若遇到旧版 DSM 不支持无 `folder_id` 全局分页或返回 `120` 参数错误，自动平滑回退到现有的 12 并发按目录拉取逻辑，并在客户端实例内记忆兼容性结果。
2. **增量快速通道（Incremental Fast-Path，日常变动同步 `< 0.8s`）**
   - 在持久化配置或元数据表记录上次完整同步水位线：`last_full_sync_at`、`last_syno_total`、`last_max_indexed_time`、`last_folder_fp`。
   - **触发条件**：当 `watch` 自动检测触发或距上次全量核对不足 24 小时且无目录结构变更时：
     - 先查 1 次 `Browse.Item.list(offset=0, limit=5, sort_by='indexed_time', sort_direction='desc')`（或对比 `total`）；
     - 若总条目数未减少（`new_total >= last_syno_total`），只向后翻页拉取 `indexed_time > last_max_indexed_time` 的增量记录（通常仅 **1 次 HTTP 请求**），仅针对增量条目执行 `UPSERT + 局部配对/哈希`；
     - 若检测到条目总数减少（发生删除）或距上次全量核对超过 `24 小时`，自动走 5 页全局拉取（约 `1.2~1.5s`）完成删除判定。

### 2.2 两级按需 SHA1 + 多线程大缓冲批提交

利用前文实测发现（范围外 `150.69 GB` 独立视频仅 `562` 个文件出现本地体积碰撞、`4,971` 个与云端待下载项候选交集），彻底停止“全盘盲算”：

1. **P0（上传作用域就绪集）**：仅计算满足以下条件且 `sha1 IS NULL` 的文件：
   - 处于当前 `upload_include / upload_exclude` 范围内；
   - 扩展名在 `media.upload_exts(include_video)` 内，或属于作用域内照片的 Live Photo 配对短视频；
   - 状态不为已忽略（`status <> 'ignored'`）。
   - **效果**：实测全库需计算字节量由 `213.26 GB` 骤降至 `62.60 GB`；若用户只勾选部分年份相册目录，首轮哈希量通常仅数 GB。
2. **P1（下载对账与本地查重按需集）**：对于 P0 之外的文件（如独立大视频），仅在以下两类高概率命中场景计算 SHA1，**其余 0 磁盘读取**：
   - **本地同大小碰撞集**：`assets` 中 `size` 出现次数 `>= 2` 且位于同一挂载统计范围内（实测全库仅 `562` 个文件 / `0.45 GB`）；
   - **云端待下载交集集**：与 `remote_assets` 中处于 `pending` / `probable_dup` 状态的云端项满足任意一条候选条件：`a.size = r.size`（且 `r.size > 0`），或 `LOWER(a.name) = LOWER(r.filename)`，或拍摄时间 `ABS(a.taken_at - r.taken_at) <= 2`。
3. **动态补算触发**：当用户在页面勾选新文件夹或开启「包含视频」时，触发一次轻量增量补算（只算新纳入范围内 `sha1 IS NULL` 的增量文件，再跑一遍 `reconcile()`）。
4. **并发磁盘 I/O 与大事务提交**：
   - 待哈希清单按 `rel` 路径排序以维持机械硬盘顺序读局部性；
   - `_sha1()` 缓冲区由 `1 MB` 增至 `4 MB`（减少系统调用）；
   - 使用 `ThreadPoolExecutor(max_workers=4)` 并行计算（Python `hashlib.sha1` 在 C 扩展内释放 GIL，可充分吃满 NAS 多盘 RAID / SSD 缓存吞吐，可配置环境变量 `SYNOFOTO_HASH_WORKERS`，默认 `4`）；
   - SQLite 批量提交间隔由每 `20` 条扩大到每 `400` 条（`fsync` 次数由 `1,147` 次锐减至约 `50` 次以内）。

### 2.3 双源并行流水线与云端索引新鲜度缓存

- **单次编排并行启动**：用户点击「同步并对账」或触发 `watch` 时，主调度器在同一轮中**并行**拉起 `synofoto.sync()`（线程 A）与 `gphotos_remote.refresh()`（线程 B）；待 A、B 都收敛且 P0/P1 哈希完成后，在单一短事务内统一执行 `gphotos_remote.reconcile()` 与 `synofoto.dedupe()`。
- **上传前 5 分钟新鲜度窗口**：改造 [uploader.py](backend/app/uploader.py#L349-L373) 的 `_pre_sync_remote()`：若 `remote_assets` 最近一次成功同步时间戳距今 `<= 300 秒`（且非显式强制刷新），点「开始上传」跳过耗时数秒至数十秒的网络拉取，直接读取本地已对账结果剔除云端重复项（`< 0.1 秒` 内立刻拉起 `gotohp`）。

### 2.4 优化前后预期性能对比表（基于 22,938 文件 / 213.26 GB 实测库）

| 场景 | 改造前耗时 | 改造后预期耗时 | 加速倍数 / 收益来源 |
|---|---|---|---|
| 首轮仅同步元数据（不含盘算） | 约 `25~40s`（~2,000 次请求） | **`1.2~1.8s`（5 次请求）** | **~20x~30x**（全局 `limit=5000`） |
| 首轮完整建库（默认不传视频） | **`715.0s`**（213.26 GB 全算） | **`45~90s`**（仅算 62.6 GB P0 + 0.45 GB P1，4 线程 4MB 缓冲） | **8x~15x**（缩范围后再降） |
| 日常增量变动同步（新增几十张） | `30~50s`（全量目录遍历+双串行） | **`0.4~1.2s`**（`indexed_time` 增量 1 次请求+极少新图算哈希） | **50x~100x+** |
| 刚对账完毕点击「开始上传」 | 等待云端全量刷新（数秒~数分钟） | **`< 0.1s` 立即发车** | **> 100x**（5 分钟新鲜度窗口跳过重拉） |

---

## 3. 模块二：适配「三步对账」的操作流程重构与就绪门禁（Readiness Gate）

彻底把系统的交互心智模型从「零散按钮各自为政」重构为严格的**三步准备 → 解锁执行**状态机：

```mermaid
stateDiagram-v2
  [*] --> Unconfigured: "未配群晖或未登 Google"
  Unconfigured --> Preparing: "点击【同步并对账】或配置变更"
  state Preparing {
    [*] --> ParallelSync: "① 群晖索引与按需哈希 || ② Google 云端索引"
    ParallelSync --> Reconciling: "③ 双向 SQL 对账与本地去重"
  }
  Preparing --> Ready: "readiness 全通过"
  Ready --> Preparing: "修改上传范围 / 视频开关 / 触发增量变动"
  Ready --> Uploading: "点击【开始上传】或自动上传静默窗到期"
  Ready --> Downloading: "点击【开始下载】"
  Uploading --> Ready: "本批完成"
  Downloading --> Ready: "本批完成"
```

### 3.1 统一三步流水线（Pipeline Bar）与主操作收敛

1. **合并顶栏按钮**：概览页右上角将原先容易让用户无所适从的「同步索引」「刷新云端」两个并列按钮合并为一个主操作按钮 **「同步并对账」**（主色调 `primary`），旁附轻量 `▾` 折叠操作保留「仅重扫群晖」「仅刷新云端」两个单步快捷入口，供高级排查使用。
2. **三步可视化进度条**：概览页顶部固定展示横向 3 步状态条（未就绪或进行中尤为突出，全部就绪后收起为紧凑绿色汇总行）：
   - **Step ① 群晖图库索引**：未配置 / 进行中（展示文件数、哈希字节进度与 ETA）/ 已完成（显示文件数与最近同步时间）；
   - **Step ② Google 云端索引**：未登录 / 拉取中（显示已拉取项数与 ETA）/ 已同步（显示云端总数与新鲜度）；
   - **Step ③ 双向对账清单**：就绪待核算 / 对账中 / 已算清（直接亮出精确的 **待上传 N 项 · 待下载 M 项**）。

### 3.2 就绪门禁（Readiness Gate）数据结构与前后端双重锁定

> [!IMPORTANT]
> **核心原则**：在系统未精确算出“哪些照片 Google 没有 / 哪些照片本地没有”之前，绝不允许触发盲传或盲下，彻底消除用户的焦虑与不确定性。

后端新增统一计算函数 `services.readiness()`，注入 `/api/overview`、`/api/overview/live`、`/api/upload`、`/api/download` 及 `/api/sidebar` 响应中：

```json
{
  "readiness": {
    "syno_synced": true,
    "syno_running": false,
    "unhashed_in_scope": 0,
    "unhashed_download_candidates": 0,
    "remote_synced": true,
    "remote_running": false,
    "reconciled": true,
    "scope_dirty": false,
    "upload_ready": true,
    "upload_reason": "",
    "download_ready": true,
    "download_reason": ""
  }
}
```

- **`upload_ready` 为 `true` 的充要条件**（任一不满足即禁止真实/模拟上传或重试）：
  1. 群晖已配置且至少完成过一次同步（`syno_synced=True`），当前不在同步中（`!syno_running`）；
  2. 当前上传范围内的待算哈希文件数为 0（`unhashed_in_scope == 0`，且 `scope_dirty == False`）；
  3. 云端索引已完成过一次同步对账（`remote_synced=True`）且当前未在刷新（`!remote_running`）；若未登录 Google 且未导入本地索引文件，则给出明确的引导原因。
- **`download_ready` 为 `true` 的充要条件**：
  1. 云端索引来源已就绪、已完成过同步（`remote_synced=True`）且当前未在刷新（`!remote_running`）；
  2. 若群晖已配置，群晖索引、P1 碰撞集哈希及 `reconcile()` 必须全部完成（防止本地明明已有该照片、却因尚未算出本地 SHA1 而被重复下载）；
  3. 若用户修改了下载筛选条件（相册/日期），筛选计数仍为实时精准。
- **前端行为**：
  - `!upload_ready` 时：上传页与概览页的「开始上传」「模拟上传」「重试失败项」全部置灰 `disabled`，队列数量处显示 `核算中…` 而非误导性的 `0` 或旧值，按钮下方直接展示 `upload_reason`（例如：`正在核算上传清单：群晖哈希剩余 3 分钟，完成后解锁`）。
  - `!download_ready` 时：下载页与概览页的「开始下载」「重试失败项」全部置灰 `disabled`，下方展示 `download_reason`。
- **后端硬拦截**：[uploader.py](backend/app/uploader.py#L64) `Uploader.block_reason()` 与 [downloader.py](backend/app/downloader.py) `Downloader.block_reason()` 在 `start()` 入口同样校验 `readiness`，即使绕过界面直接调 API 也会被安全拦截（返回 `403/409` 及可读中文原因）。

---

## 4. 模块三：自动上传一体化（内含变动检测 + 三级防抖）

解决当前「自动检测在设置页、自动上传在上传页、一边导照片一边反复启动上传任务」的碎片化痛点：

### 4.1 开关体验重构：开启「自动上传」即全自动闭环

- **能力内聚**：在上传页开启 **「自动上传」** 时，后端与前端调度逻辑将其视为「全自动托管模式」——**自动开启群晖 Photos 变动轻量探测（无需用户再去设置页另开「自动检测变动」）+ 自动防抖增量对账 + 自动入队上传**。
- **设置页联动**：设置页群晖卡片保留「自动检测变动」开关并标注说明；当上传页已开启「自动上传」时，设置页的该开关展示联动状态徽章（`由「自动上传」自动托管启用`），提示用户无需重复设置；用户关闭「自动上传」时，可根据需要决定是否仅保留自动索引而不自动上传。

### 4.2 三级防抖与运行中热追加（彻底终结任务频繁重新开始）

```mermaid
flowchart LR
  Write["群晖新增/导入照片\n(持续写入中)"] --> L1["第 1 级: 写入稳定防抖\n每 30s 探测, 变动则重置 90s 滑动窗"]
  L1 -->|"连续 90s 无新变动"| Sync["增量同步 + 云端快速对账"]
  Sync --> Branch{"当前上传器状态?"}
  Branch -->|"running 或 paused"| Hot["热追加 enqueue_new_units()\n不重启 gotohp / 沿用当前 #run_id"]
  Branch -->|"idle 空闲"| L2["第 2 级: 发车静默聚批窗 60s\n期间有新变更则顺延合并"]
  L2 -->|"60s 期满且在时间窗内"| Start["合并为单一批次启动上传"]
```

1. **第 1 级：写入稳定滑动防抖（`WATCH_INTERVAL = 30s` 探测，`WATCH_DEBOUNCE = 90s` 滑动稳定窗）**
   - 改造 [monitor.py](backend/app/monitor.py#L139-L180) `check_watch()`：当手机相册备份或电脑向群晖连续写入数百张照片时，只要每隔 `30s` 探测到的指纹（最新 5 张 + 目录数 + 相册统计）仍在跳动，就**不断推后 `watch_deadline = now + 90s`**。
   - **取消冷却期卡死问题**：原先 `WATCH_COOLDOWN` 会导致紧邻的下一批修改延迟很久或边界漏掉；改为「只有当群晖侧连续 **90 秒**无新文件写入才触发 1 次增量同步」，写入途中零打扰、写完一口气同步完。
2. **第 2 级：运行中热续接 + 发车前静默聚批窗（`AUTO_UPLOAD_QUIET = 60s`）**
   - **若上传任务正在 `running` 或 `paused`**：绝对禁止终止或重开任务！增量对账结束后直接调用 [uploader.py](backend/app/uploader.py#L268-L315) `enqueue_new_units()` 将新增单元无缝追加到当前 `#run_id` 的队尾（同时把 `sync_now` 期间的新增入队纳入 `_loop` 批间衔接），只动态累加 `runs.total` 与 `bytes_total`。
   - **若上传任务当前处于空闲**：不立刻在 0 秒启动，而是进入 **`60s` 发车聚批倒计时**（设置 `pending_auto_upload_at = now + 60s`）。倒计时期间若用户又导入一批照片，倒计时重置顺延；前端状态条清晰展示 `已就绪 N 项，将在 XX 秒后自动开始（也可点立即开始）`。期满后统一建一个 `#run_id` 集中开传。
3. **第 3 级：配置操作防抖（`SCOPE_DEBOUNCE = 3s`）**
   - 用户在「上传目录」树连续快速点击勾选/取消 `5` 个子目录，或切换「包含视频 / Live Photo」开关时，记录 `scope_dirty = True` 并触发 3 秒防抖定时器，等操作停稳 `3s` 后一次性合并补算受影响目录的 P0 哈希、重建 `catalog.snapshot()` 与更新对账状态——避免用户点 5 下触发 5 次无意义的全库算力抖动，且调整范围时不强杀当前进行中的任务（若需缩小当前在跑范围，给明确提示由用户决定是否停止当前批）。

---

## 5. 模块四：前端卡顿根治与高性能渲染方案

针对“操作或刷新时偶尔明显卡顿、点击按钮没反应、滚动掉帧”的问题，定位到 5 处具体性能瓶颈并给出根治方案：

| 根因编号 | 现状代码定位 | 导致的卡顿现象 | 优化改造方案 |
|---|---|---|---|
| **FE-1** | [index.html](backend/app/static/index.html#L312-L328) `tickOverview` | 1. 每秒全量 `innerHTML` 替换整个 `#ov-tasks` / `#ov-status`，频繁摧毁按钮 DOM 导致**点击偶发吞掉**；<br>2. 空闲时每 `15s` 无条件执行整页 `viewOverview(m)`，**页面滚动位置重置/闪烁、图表 SVG 重绘** | 1. **删除 15 秒无条件整页重绘**，仅在 `busy -> idle` 跃迁瞬间局部刷新挂载与统计；<br>2. 引入轻量 `patchHtml(el, html)`（比对内容摘要，相同零操作；存在 `:hover`/聚焦/`data-busy` 按钮时不替换按钮区 DOM）；<br>3. 进度条宽度与数字走原地 `style.width` 与 `textContent` 微更新 |
| **FE-2** | [download.py](backend/app/api/download.py#L18-L34) 与 [index.html](backend/app/static/index.html#L559-L570) | 下载页 `tickDownload` 每 3 秒请求重型 `/api/download`，每次都执行 2 次 `candidates()` 全表扫描、`GROUP BY` 相册聚合和磁盘 `statvfs` | 新增轻量接口 `GET /api/download/status`（仅返回 `summary.counts`、`progress`、`status`、`readiness`、`runs` 前 10 条），轮询切到轻量接口；仅状态跃迁或改筛选设置时调一次 `/api/download` |
| **FE-3** | [library.py](backend/app/api/library.py#L24-L29)、[synofoto.py](backend/app/synofoto.py#L1075-L1085) 与文件表 | 图库/下载表格一页展示 50~100 张图片，`<img>` 并发拉图瞬间占满浏览器 HTTP/1.1 **同源 6 个 TCP 连接上限**，导致用户的设置保存、暂停/停止等 `/api/*` 控制请求被排队阻塞数秒（**点击卡死最主要原因**） | 1. **后端缩略图磁盘缓存**：首次从群晖或 Google 取回后缓存到 `work/thumbs/`（`Cache-Control: private, max-age=86400` + `ETag`），二次访问 1ms 直出；<br>2. **前端缩略图 3 路限流队列**：表格仅写 `data-src`，由 `IntersectionObserver` 在进入视口时入队，全局最多 **3 路并发**拉图，切页或筛选时立即清空队列并中止离屏加载，**永远为控制 API 保留 3 条空闲通道** |
| **FE-4** | [index.html](backend/app/static/index.html#L25-L41) CSS | `body { background-attachment: fixed }` 叠加数十张卡片 `backdrop-filter: blur(30px)`，高分屏滚动时触发浏览器整屏重新光栅化掉帧 | 1. 渐变背景迁移到独立 `body::before` 固定合成层（`transform: translateZ(0)`）；<br>2. 主滚动区域普通 `.card` 收敛为轻量 `blur(14px)` 或高不透明半透底色，仅侧边栏、Modal、Toast 保留强磨砂效果 |
| **FE-5** | [index.html](backend/app/static/index.html#L969-L984) `VIEWS` | 页面切到后台标签页或最小化后，定时器仍每 1s~5s 持续向 NAS 发请求空转 | 监听 `visibilitychange`：标签页不可见时自动暂停页面与侧边栏定时器；切回前台时立刻执行一次静默增量刷新 |

---

## 6. 模块五：全链路进度条「预计剩余时间（ETA）」与 UI 视觉对齐规范

### 6.1 所有进度条统一展示「预计剩余时间」

当前「群晖索引」与任务副标题仅用 `dur(started_at)` 显示**已运行时间**，导致用户无法判断还要等多久。统一升级所有 4 条异步进度的计时体系：

1. **群晖索引阶段**（[synofoto.py](backend/app/synofoto.py#L34)）
   - 进度结构新增字节维指标：`hash_bytes_total`、`hash_bytes_done`、`speed_bps`、`eta_seconds`。
   - **按字节算 ETA（杜绝数量均摊失真）**：大文件（RAW / Live 视频）与小 JPEG 混杂时，按文件个数估算会剧烈跳变；改为 `rem_bytes / ewma_bps`。拉目录/拉列表阶段同样统计 `folders_done / folders_total` 速率给出估算。
2. **Google 云端索引阶段**（[gphotos_remote.py](backend/app/gphotos_remote.py#L446)）
   - 基于上次同步条数作为参考总量 `prev_total`，根据实时分页写入速率 `items_per_sec` 算出 `eta_seconds`（若总条数持续上涨超出历史值则显示 `预计剩余 约 30 秒内` 或不确定脉冲）。
3. **上传与下载运行阶段**（[uploader.py](backend/app/uploader.py#L85-L109)、[downloader.py](backend/app/downloader.py#L220-L250)）
   - **剔除秒跳过文件的速率污染（重要修复）**：目前 `_done()` 把 `remote_duplicate` 和本地跳过项也计入 `_run_bytes_done`，导致连续跳过旧照片时 `speed_bps` 虚高至数百 MB/s、ETA 失真。改造后拆分为两套计数：
     - `bytes_done` / `processed`：用于渲染总进度百分比（包含跳过）；
     - **`net_bytes_done` + `inflight` 实时字节增量**：仅统计真实经过网络传输的字节，配合 **EWMA（指数加权移动平均，alpha=0.3）** 平滑速度，计算 `eta_seconds = (bytes_total - bytes_done - inflight_done_bytes) / net_ewma_bps`。
4. **前端统一展示文案规范**
   - 进度条右侧/主提示位固定显示 **`预计剩余 X 分钟`**（`< 60s` 显示精确秒数如 **`预计剩余 25 秒`**，`> 90 分钟` 显示小时）；
   - 采样前 3 秒或速率尚未收敛时显示 **`正在估算剩余时间…`**；
   - 次级细节（如 `18.4 MB/s · 已用 2 分钟`）弱化为灰色辅助文案放于下方，**一眼只看剩多久**。

### 6.2 设置页表单对齐修复与全站 UI 打磨

#### 截图所示设置页输入框错位根因与像素级修复

从上传截图中可以看到前 3 行（群晖地址、账号、密码）与第 4 行（两步验证码）左边缘明显错开，直接原因是 [index.html](backend/app/static/index.html#L98) 的 CSS 选择器不一致：
- 目前仅写了 `.ctl input[type=text], .ctl input[type=password] { width: 230px }`；
- 前三行是直接放在 `.ctl-wrap` 下的单 `<input>`（未包裹 `.ctl`），没有任何 `width` 声明，退化为浏览器原生默认宽度（约 `175px`）；第 4 行因为右侧挂了「清除」按钮而被 `.ctl` 包裹，宽度跳变成 `230px + 8px + 按钮宽`，导致第 4 行左侧比前三行突出一大截；
- 同时设置页与下载页还分散着 `.port{width:76px}`、`style="width:110px"`、`style="width:260px"` 等临时宽度，整体右侧边缘也参差不齐。

**统一表单网格对齐规范**：
1. **引入全局控件列宽 CSS 变量**：`:root { --ctl-w: 280px }`（已定稿：桌面端固定 `280px`，窄屏 `<= 640px` 自动切换为 `100%`）。
2. **所有表单输入/下拉框强制同宽**：
   - `.form .ctl-wrap > input[type=text]`, `.form .ctl-wrap > input[type=password]`, `.form .ctl-wrap > input[type=number]`, `.form .ctl-wrap > select`, `.form .ctl-wrap > .ctl` **全部统一设为 `width: var(--ctl-w); max-width: 100%`**。
3. **复合行内弹性缩放（左右边界严格齐平）**：
   - 当某一行带右侧辅助按钮（如 `[6 位验证码] + [清除]`、`[代理地址] + [测试]`、`[授权码] + [清除]`、`[开始日期] — [结束日期]`）时，外层 `.ctl` 固定 `width: var(--ctl-w)`，内部 `<input>` 设为 `flex: 1; min-width: 0; width: auto`，按钮保持 `flex: none`。
   - **效果**：所有输入框与复合控件块的**左边界在垂直线上 100% 对齐，右边界同样 100% 贴齐卡片右侧**。
4. **清除散落硬编码宽度与移动端自适应**：
   - 删除 `.port` 及下载页 `110px / 260px` 内联 `style`，数字框（如端口号 `465`、最低空间 `20 GB`）按 `var(--ctl-w)` 或固定对齐槽展示；
   - `@media (max-width: 640px)` 下 `.form .item` 自动转为纵向 `flex-direction: column; align-items: stretch`，`--ctl-w` 自动变为 `100%`，彻底消除窄屏挤压。
5. **交互可见性增强**：对所有被 `readiness` 或硬开关 `disabled` 的操作按钮，不再只依赖电脑端鼠标悬停 `title`，而是在按钮下方/状态行用 `.hint` 明文显示禁用原因，保证手机浏览器与桌面一目了然。

---

## 7. 模块六：审计主动补充的 4 项隐藏缺陷修复

在排查上述流程与数据库时，我们额外定位到 4 个当前线上潜在的隐蔽 Bug，纳入本版一并修复：

> [!WARNING]
> 以下 4 个缺陷在目前线上版（v1.1.4）均真实存在且影响对账准确性与系统流畅度，建议在 Phase A / C 中优先一并合入。

### Bug 1：`ITEM_VARIANTS` 顺序颠倒导致 `syno_cache_key` 100% 丢失
- **代码定位**：[synofoto.py](backend/app/synofoto.py#L387-L388)
- **问题根因**：`ITEM_VARIANTS = [{}, {'additional': '["thumbnail"]'}, ...]` 把空参数 `{}` 放在第一位且 `_try_call` 会记住最先成功的写法，导致带 `["thumbnail"]` 的变体**永远不会被调用**。结果是全库 2.2 万张照片的 `assets.syno_cache_key` 全为 `NULL`，既让缩略图每次命中降级缓存，也让群晖侧修图后的缓存键变化检测失效。
- **修复方案**：将带 `additional=["thumbnail"]` 的版本置于列表首位（`[{'additional': '["thumbnail"]', '_v': '4'}, {'additional': '["thumbnail"]', '_v': '2'}, {'additional': '["thumbnail"]'}, {}]`）。

### Bug 2：自动上传/下载任务的邮件冷却 `cooldown=1440` 形同虚设
- **代码定位**：[uploader.py](backend/app/uploader.py#L744-L746)、[downloader.py](backend/app/downloader.py#L848-L851)
- **问题根因**：通知发射时传入的是每次递增的 `key=f'run-{run_id}'`，导致同一 `key` 冷却 1440 分钟的去重逻辑永远不会命中——开启自动上传后只要偶有碎片触发，就会连续发出多封完成邮件轰炸邮箱。
- **修复方案**：区分「手动触发」与「自动/定时触发」：手动任务保留 `run-{run_id}` 即时通知；自动触发且无报错的常规完成通知改用固定冷却键 `key='auto-upload-done'`（配合 180 分钟冷却合并通知），凡出现失败项（`warning / error / critical`）则不受冷却限制立即邮件告警。

### Bug 3：Google 云端已删除照片在本地永久残留「已在 Google」状态，无法重传
- **代码定位**：[gphotos_remote.py](backend/app/gphotos_remote.py#L361-L432)
- **问题根因**：全量刷新云端索引时 `_upsert` 只执行 `INSERT ... ON CONFLICT DO UPDATE`，**从未删除或回收已经从 Google 相册彻底消失的记录**。一旦用户在 Google 相册网页端误删或主动删掉某些照片想重新上传，本地 `remote_assets` 依然存着旧记录，每次对账仍把它锁定为 `remote_duplicate`，永远传不上去。
- **修复方案**：完整云端索引刷新（非报错/非局部更新且返回非空安全阈值内）提交后，清理 `synced_at < stamp AND download_status <> 'done'` 的过期云端记录（同时尊重 `download_ledger`），并将原本依赖该过期记录标为 `remote_duplicate`（且不在本地已传账本）的本地资产恢复为 `pending` 状态。

### Bug 4：哈希计算期间 `db.bump()` 引发前端轮询全表重构锁争用
- **代码定位**：[db.py](backend/app/db.py#L115-L122)、[synofoto.py](backend/app/synofoto.py#L752-L760)、[catalog.py](backend/app/catalog.py#L160-L227)
- **问题根因**：群晖哈希计算期间虽然使用的是同一连接并在结束时才 `bump()`，但一旦未来改为分段提交或多处状态写库，会触发 `db_version()` 递增，导致 `catalog.snapshot()` 被迫重新全量拉取 `22,938` 行重建树统计；此外当前在 `sync()` 期间前端不断拉取 `/api/library/files` 或 `/api/upload` 也会和后台长事务抢锁或触发高 CPU 树遍历。
- **修复方案**：哈希补算中间批次写库明确不递增 `db_version`（因未改变目录与上传状态），待 `reconcile()` / `dedupe()` 真正更新状态后再统一 `bump() + catalog.invalidate()`；配合前端就绪门禁与轻量 status 接口，同步期间几乎零全表快照重建。

---

## 8. 分阶段实施路线图、文件改动清单与验收标准

建议按 **4 个渐进式里程碑** 顺序开发与单元测试验证（每完成一个 Phase 可独立验证合并）：

| 阶段 | 核心内容 | 主要修改文件 | 关键单元测试与验收标准 |
|---|---|---|---|
| **Phase A**<br>百倍提速与数据一致性 | 1. `Browse.Item.list` 全局分页 + `indexed_time` 增量快速通道；<br>2. P0/P1 两级按需 SHA1 + 4 线程 4MB 缓冲 + 400 条批提交；<br>3. 修复 `ITEM_VARIANTS` 顺序、云端已删记录清理、哈希期间零锁争用 | `synofoto.py`<br>`gphotos_remote.py`<br>`catalog.py`<br>`db.py` | 1. 新增假 DSM 全局分页 & 增量快速通道单测；<br>2. 新增 P0/P1 跳过独立视频单测；<br>3. 实测 2.3 万文件增量同步 `< 1.5s`，首轮默认范围读盘量下降 `>= 70%` |
| **Phase B**<br>就绪门禁与自动上传防抖 | 1. 统一 `services.readiness()` 计算与 API 注入；<br>2. 上传/下载前后端双重门禁拦截；<br>3. 「自动上传」内聚变动探测；<br>4. 90s 滑动防抖 + 60s 发车聚批 + 运行中热追加 + 3s 配置防抖 + 邮件冷却 key 修复 | `services.py`<br>`monitor.py`<br>`uploader.py`<br>`downloader.py`<br>`api/overview.py`<br>`api/upload.py`<br>`api/download.py`<br>`api/library.py` | 1. 未核算完成时调用 `start()` 强制报错拦截；<br>2. 模拟连续写入 3 批照片验证 90s 窗口重置、运行中热追加不新开 `#run_id`；<br>3. 5 分钟云端新鲜度窗口跳过重复 `gpmc` 拉取验证 |
| **Phase C**<br>轻量轮询、缩略图缓存与精准 ETA | 1. 新增 `GET /api/download/status`；<br>2. 群晖与云端缩略图磁盘缓存（带容量淘汰与 HTTP 缓存头）；<br>3. 群晖哈希/云端索引/上传/下载全链路 EWMA 字节级 ETA（剔除跳过项污染） | `api/download.py`<br>`api/library.py`<br>`synofoto.py`<br>`gphotos_remote.py`<br>`uploader.py`<br>`downloader.py` | 1. 跳过 `remote_duplicate` 项时网络速率与 ETA 不虚高；<br>2. 缩略图二次访问 `0` 次穿透到群晖/Google 且响应 `< 10ms` |
| **Phase D**<br>前端重构、防卡顿与视觉对齐 | 1. 顶部三步流水线 + 合并「同步并对账」主操作；<br>2. 就绪门禁按钮禁用态与原因明文展示；<br>3. `patchHtml` + 删除 15s 整页重绘 + 缩略图 3 路限流懒加载 + CSS 合成层减负 + 可见性休眠；<br>4. 全站进度条以「预计剩余时间」为主视角；<br>5. `--ctl-w: 280px` 表单左右边界像素级对齐 | `backend/app/static/index.html`<br>`backend/tests/` | 1. 前端语法与 DOM 自检脚本全通过；<br>2. 浏览器验证设置页所有输入行左右边界 100% 垂直对齐（含移动端自适应）；<br>3. 万级图库快速滚动 60fps、切页与暂停/停止零卡顿；<br>4. 全量 `pytest` 绿灯后构建并部署到 NAS |

---

## 9. 已确认参数定案与新增接口契约（Frozen Specs）

### 9.1 已冻结核心参数表

| 参数常量 | 默认值 | 作用说明 |
|---|---|---|
| `SYNO_GLOBAL_PAGE_LIMIT` | `5000` | 群晖全局 `Browse.Item.list` 单页拉取条数（`Browse.Folder.list` 提至 `1000`） |
| `SYNOFOTO_HASH_WORKERS` | `4` | 按需 SHA1 并发计算线程数（支持同名环境变量覆盖） |
| `HASH_CHUNK_BYTES` | `4 * 1024 * 1024`（`4 MB`） | 单次读盘计算 SHA1 缓冲区大小 |
| `HASH_COMMIT_BATCH` | `400` | SHA1 结果批量写入 SQLite 提交间隔（不触发中间轮 `db_version` 递增） |
| `WATCH_INTERVAL` | `30` 秒 | 群晖 Photos 变动轻量探测间隔 |
| `WATCH_DEBOUNCE` | `90` 秒 | 群晖持续写入滑动稳定窗口（探测到指纹变化即重置顺延） |
| `AUTO_UPLOAD_QUIET` | `60` 秒 | 上传器空闲状态下，对账就绪后自动发车前静默聚批窗；运行/暂停中则为 `0` 秒，直接热追加不重开 `#run_id` |
| `SCOPE_DEBOUNCE` | `3` 秒 | 前端目录勾选、视频/Live Photo 开关连续变更合并防抖窗口 |
| `REMOTE_FRESH_SECONDS` | `300` 秒（`5` 分钟） | 云端索引新鲜度复用窗口；命中窗口内点击「开始上传」跳过重复 `gpmc` 网络拉取 |
| `AUTO_ALERT_COOLDOWN_MIN` | `180` 分钟 | 自动任务无报错完成的邮件通知合并冷却（固定键 `auto-upload-done` / `auto-download-done`）；有失败项则不冷却立即告警 |
| `THUMB_MAX_CONCURRENCY` | `3` 路 | 前端表格缩略图全局最大在途请求并发数，为控制 API 保留连接 |
| `THUMB_CACHE_MAX_MB` | `200 MB` | 后端 `work/thumbs/` 本地缩略图磁盘缓存 LRU 容量上限 |
| `--ctl-w` | `280px` | 桌面端设置/表单输入、下拉与复合 `.ctl` 控件统一总宽（视口 `<= 640px` 自动为 `100%`） |

### 9.2 新增与扩展接口契约

1. **`POST /api/pipeline/sync`**
   - 请求体（可选）：`{"scope": "both" | "syno" | "remote", "force_full": false}`。
   - 语义：默认 `scope="both"` 一键并行编排「群晖索引 + Google 云端索引 + 两级按需 SHA1 + 双向 SQL 对账」，供顶部主按钮「同步并对账」调用；也可传 `"syno"` 或 `"remote"` 供高级菜单单独触发单边同步。
2. **`GET /api/download/status`**
   - 语义：毫秒级轻量轮询端点，仅返回 `summary.counts`、`progress`、`status`、`readiness` 及最近 `10` 条 `runs`，替代下载页 3 秒一次的全量 `/api/download`。
3. **全链路统一进度与 ETA 字段**
   - `syno`、`download_progress`、`upload.status`、`download.status` 统一包含 `speed_bps`（或 `items_per_sec`）与 `eta_seconds: int | null`；速率基于真实磁盘/网络字节采用 EWMA 平滑，剔除 `remote_duplicate` 秒跳过项造成的假速率污染。

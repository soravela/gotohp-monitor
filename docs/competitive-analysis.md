# 同类产品调研与功能取舍

> 调研时间：2026-12。各产品功能会随版本变化，标注“待复核”的条目需在实施前对照官方文档确认。

## 调研对象

| 产品 | 定位 | 与本项目相关的能力 |
| --- | --- | --- |
| Immich | 自托管照片备份 | 上传前按校验和批量查重、后台作业面板、重复项审核、Live Photo 关联、外部图库扫描 |
| PhotoPrism | 自托管照片管理 | 索引与导入分离、Stacks（Live Photo、RAW+JPEG、编辑版归组）、按哈希防重复导入 |
| Synology Photos | 群晖原生相册 | 手机备份去重、个人/共享空间、`@eaDir` 缩略图目录 |
| Google Photos | 云端目标 | 上传端按内容去重（待复核）；节省空间模式会重新压缩；Takeout 导出；Library API 自 2025-03 起只能读取应用自身创建的内容（待复核） |
| rclone / gphotos-sync | 同步工具 | 增量对比、dry-run、限速；只能看到 API 可见内容 |

## 关键结论

> v2 修订（2026-12-13）：已确认使用原始画质、以 gotohp 为上传核心。gotohp 上传时会按哈希跳过账号中已有的文件，因此远端已有识别以上传回执为主，Takeout 导入和弱匹配降为 P2，详见 [开发计划](development-plan.md) 第 5 节。

1. 远端查重不能依赖官方 API 枚举整个图库。主数据源是 Google Takeout 导出、gotohp 台账和上传回执中的远端 ID。
2. 节省空间模式下远端文件被重新编码，字节哈希无法匹配原件，需要“弱匹配”并人工确认。
3. 远端存在性必须分三态：确定有、确定无、未知。未知不能当作已有而跳过，也不能当作确定没有。
4. 群晖目录有大量系统文件，扫描必须内置忽略规则。
5. 监控页要回答“现在卡在哪”：作业进度、最近成功时间、失败原因分布，而不只是计数。

## “本地未上传但 Google 已有”的处理流程

| 情况 | 判定 | 状态 | 是否进入上传候选 |
| --- | --- | --- | --- |
| Takeout/台账中有相同 SHA-1 或 SHA-256 | 字节级确认 | `remote_duplicate`，回填 `remote_id` | 否 |
| 哈希不同，但拍摄时间 ±2 秒、原文件名、宽高比一致 | 弱匹配（多为节省空间压缩） | `remote_probable` | 否，人工确认前挂起 |
| 索引覆盖了该拍摄时间段，且没有匹配 | 确定远端无 | `pending` / `new` | 是 |
| 没有可用索引 | 未知 | `pending`，`remote_presence=unknown` | 是，页面提示“远端未核对”，依赖上传端去重并回填回执 |

人工确认 `remote_probable` 后转为 `remote_duplicate`；驳回则回到 `pending`。远端索引被删除或过期时，相关资产回到 `unknown`，不会静默漏传。

## 功能清单与优先级

### P0：只读阶段即可做，风险低

| 功能 | 借鉴自 | 设计要点 |
| --- | --- | --- |
| 群晖忽略规则 | Synology Photos、Immich | 默认忽略 `@eaDir`、`#recycle`、`#snapshot`、`.@__thumb`、`.DS_Store`、`Thumbs.db`、`._*`；`IGNORE_GLOBS` 可追加 |
| 文件稳定性检测 | Immich 外部图库 | 两次扫描间 size/mtime 不变才计算哈希；写入中的文件标记 `settling` |
| 快速变更判定 | rclone | 先比较 size + mtime + inode，有变化才重算哈希，降低 NAS IO |
| 多来源远端索引 | Immich 预检 | `remote_objects.source` 支持 `takeout`、`gotohp_ledger`、`upload_receipt`、`manual`；同时保存 SHA-1 与 SHA-256 |
| Takeout 导入器 | Google Takeout | 扫描解压后的 Takeout 目录，计算哈希，读取同名 `.json` 侧车中的拍摄时间和标题，记录覆盖时间段 |
| 三态远端存在性 | — | `remote_presence`：`confirmed` / `absent` / `unknown`；索引导入批次写入 `remote_index_runs` |
| 弱匹配 | PhotoPrism | 拍摄时间 ±2 秒 + 原文件名 + 宽高比 → `remote_probable`，人工确认后才跳过 |
| 上传前预检接口 | Immich 批量查重 | `POST /api/uploads/precheck` 输入哈希列表，返回 `accept` 或 `reject` + 原因 |
| 作业面板 | Immich 作业页 | 扫描、哈希、配对、索引导入的进度、耗时、失败数、上次成功时间 |
| 告警 | 通用 | 统一使用 Bark 推送；规则、级别、冷却与恢复通知见 [开发计划](development-plan.md) M3 |
| 页面访问控制 | 全部 | 内置登录或仅允许 DSM 反向代理访问；默认只绑定内网 |

### P1：阶段 2 前完成

| 功能 | 借鉴自 | 设计要点 |
| --- | --- | --- |
| 资产分组（Stacks） | PhotoPrism | 统一 `asset_groups`：Live Photo、RAW+JPEG、编辑版 `IMG_E1234`、连拍；组内成员不参与跨组去重，避免拆散配对 |
| EXIF 元数据 | Immich、PhotoPrism | 拍摄时间、设备型号、Apple `ContentIdentifier`；按拍摄月份统计未上传 |
| 近似重复提示 | Immich 重复项审核 | 感知哈希 dHash，只提示，不自动跳过，不删除 |
| 私有缩略图缓存 | 全部 | 生成到 `data/thumbs`，不写媒体目录，可关闭 |
| 墓碑与回收期 | Synology、Immich 回收站 | 本地删除保留 30 天墓碑，人工确认后才进入远端删除评估 |
| 清单导出 | — | 未上传、失败、重复、弱匹配清单导出 CSV |
| 配额与画质监控 | Google Photos | 记录账号存储模式（原始画质 / 节省空间）与已用空间，节省空间模式自动启用弱匹配 |

### P2：稳定后评估

| 功能 | 借鉴自 | 设计要点 |
| --- | --- | --- |
| 多账号路由规则 | Immich 多用户 | 目录前缀 → Google 账号 + 目标相册 |
| 文件夹 → 相册映射 | gphotos-sync | 只对本项目创建的相册生效 |
| 定期报告 | — | 每周汇总新增、上传、失败、重复 |
| 限速与时间窗 | rclone | 上传只在夜间窗口执行，带宽上限可配 |

### 不纳入

人脸识别、地图、AI 搜索、分享相册、在线编辑。这些属于相册浏览产品，Synology Photos 和 Google Photos 已提供，不是上传监控的职责。

## 对现有设计的修正

- `remote_duplicate` 细分为字节级确认的 `remote_duplicate` 和弱匹配待确认的 `remote_probable`。
- 上传候选增加 `remote_presence` 字段，`unknown` 时页面提示“远端未核对”。
- 远端索引记录来源和导入时间；超过 `REMOTE_INDEX_MAX_AGE_DAYS` 时页面告警。
- 哈希从只存 SHA-256 扩展为 SHA-256 + SHA-1，兼容不同来源的索引。

# 数据模型与 API

## SQLite 表

### assets

本地资产台账。

| 字段 | 说明 |
| --- | --- |
| `id` | 主键 |
| `local_path` | NAS 内绝对路径或规范化相对路径 |
| `relative_path` | 相对相册根目录 |
| `content_hash` | SHA-256，可先用快速哈希再复核 |
| `size_bytes` | 文件大小 |
| `mtime_ns` | 修改时间，纳秒精度 |
| `inode` | 文件 inode，辅助识别移动 |
| `media_type` | `photo`、`video`、`live_photo_photo`、`live_photo_video`、`other` |
| `taken_at` | EXIF 或文件名解析出的拍摄时间 |
| `live_pair_id` | Live Photo 配对 ID |
| `upload_status` | 上传状态 |
| `remote_id` | 远端资产 ID |
| `remote_verified_at` | 最近远端确认时间 |
| `retry_count` | 重试次数 |
| `last_error` | 最近错误 |
| `deleted_at` | 本地软删除时间 |
| `updated_at` | 更新时间 |
| `canonical_asset_id` | 本地重复内容指向的规范资产 |
| `sync_reason` | `new`、`changed`、`remote_duplicate` 或空 |
| `remote_presence` | `confirmed`、`probable`、`absent`、`unknown`（规划中） |

唯一约束：`content_hash + size_bytes` 可用于候选去重，`relative_path` 用于路径唯一性。移动和改名时保留同一 `id`。

### live_photo_pairs

| 字段 | 说明 |
| --- | --- |
| `id` | 配对 ID |
| `photo_asset_id` | 照片资产 |
| `video_asset_id` | 视频资产 |
| `match_method` | `filename`、`taken_at`、`apple_metadata`、`manual` |
| `confidence` | 匹配置信度 |
| `status` | `paired`、`pending`、`conflict`、`orphan` |
| `verified_at` | 最近验证时间 |

### jobs

持久化任务队列。

| 字段 | 说明 |
| --- | --- |
| `id` | 主键 |
| `asset_id` | 关联资产 |
| `operation` | `scan`、`hash`、`upload`、`pair`、`remote_check`、`local_delete` |
| `idempotency_key` | 幂等键 |
| `status` | `queued`、`running`、`succeeded`、`failed`、`cancelled` |
| `attempt` | 执行次数 |
| `next_run_at` | 下次执行时间 |
| `locked_by` | 执行者标识 |
| `locked_until` | 锁过期时间 |
| `payload` | JSON 参数 |
| `result` | JSON 结果 |
| `error` | 错误详情 |

### remote_objects

远端资产快照。

| 字段 | 说明 |
| --- | --- |
| `remote_id` | 远端 ID |
| `content_hash` | SHA-256，如来源可提供 |
| `sha1` | SHA-1，兼容部分导出工具（规划中） |
| `filename` | 远端文件名 |
| `taken_at` | 拍摄时间，用于弱匹配（规划中） |
| `created_at` | 远端创建时间 |
| `last_checked_at` | 最近核对时间 |
| `source` | `takeout`、`gotohp_ledger`、`upload_receipt`、`manual` |

### remote_index_runs（规划中）

每次远端索引导入一条记录：来源、导入时间、对象数、覆盖的拍摄时间范围。用于判断远端存在性是 `absent` 还是 `unknown`，并在索引过期时告警。

### google_accounts

| 字段 | 说明 |
| --- | --- |
| `email` | Google 邮箱，仅作标识 |
| `display_name` | 页面备注名 |
| `credentials_profile` | OAuth 凭据配置名，不保存 token |
| `backup_targets` | JSON 数组，一个账号可绑定多个目标相册/文件夹 |
| `status` | `active` 或 `paused` |
| `last_checked_at` | 最近远端核对时间 |

### events

审计日志，记录文件变化、状态变化、人工操作和任务结果，只追加不修改。

### settings

保存扫描路径、忽略规则、时区、并发数、重试策略和危险操作开关。

## REST API

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| `GET` | `/api/summary` | 总览统计 |
| `GET` | `/api/assets` | 资产清单与筛选 |
| `GET` | `/api/assets/{id}` | 资产详情、配对、任务历史 |
| `GET` | `/api/live-photos` | 配对与待配对清单 |
| `POST` | `/api/live-photos/{id}/verify` | 人工确认或解除配对 |
| `GET` | `/api/jobs` | 队列与失败任务 |
| `POST` | `/api/jobs/{id}/retry` | 重试任务 |
| `POST` | `/api/scans/start` | 触发全量扫描 |
| `GET` | `/api/uploads/candidates` | 新增、修改和失败重试上传候选 |
| `POST` | `/api/remote-index/import` | 导入 Google Photos SHA-256 索引 |
| `POST` | `/api/uploads/precheck` | 上传前按哈希预检，返回 accept/reject（规划中） |
| `GET` | `/api/google/accounts` | Google 账号与可选备份目标 |
| `POST` | `/api/google/accounts` | 新增 Google 账号 |
| `PATCH` | `/api/google/accounts/{id}` | 更新账号或多选备份目标 |
| `POST` | `/api/sync/preview` | 生成差异预览，不执行 |
| `POST` | `/api/sync/apply` | 执行已确认的差异 |
| `GET` | `/api/gotohp/status` | 阶段 0 只读状态 |
| `GET` | `/api/health` | 服务健康与依赖状态 |

所有执行性接口默认需要人工确认参数，例如 `confirm: true`，并记录到 `events`。

## 前端页面状态

- `uploaded / remote_verified`：本地存在，远端确认存在。
- `uploaded / unverified`：本地或现有台账标记上传，但未完成远端核对。
- `pending`：本地存在，尚未上传。
- `duplicate_local`：同一 SHA-256 + 大小已在本地存在，只保留一个规范资产。
- `remote_duplicate`：同一 SHA-256 已出现在导入的远端索引，关联 `remote_id`。含义是“Google 已有，无需上传”，不是删除候选。
- `remote_probable`：哈希不同，但拍摄时间、文件名、宽高比吻合（常见于节省空间模式重压缩），人工确认前不上传（规划中）。
- `failed`：上传失败，需要人工或自动重试。
- `skipped`：现有 gotohp 明确跳过。
- `pending_pair`：Live Photo 缺另一侧。
- `conflict`：本地与远端内容或路径不一致。
- `missing_remote`：本地存在但远端不存在。
- `local_missing`：远端存在但本地不存在。


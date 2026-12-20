# 架构设计

## 目标

在 Synology NAS 上建立独立于现有 `gotohp` 的监控与同步系统：

1. 提供前端监控台，展示已上传、未上传、失败、重试中、待配对的资产。
2. 检测相册目录的新增、修改、改名、移动和删除。
3. 自动识别并配对 iOS Live Photo 的照片与视频组件。
4. 在远端能力可验证后，提供可审计的双向同步。

## 总体架构

```text
Synology NAS
├── /volume1/photo 或用户相册目录
│   ├── 媒体文件
│   └── 文件事件
├── gotohp-monitor-data
│   ├── monitor.db        SQLite 台账与任务队列
│   ├── config.yaml       运行配置
│   └── logs/
└── Container Manager
    ├── web-api          Web 页面 + REST API
    ├── watcher          文件监听 + 全量扫描
    ├── worker           上传、配对、远端核对
    └── scheduler        定时任务触发器
```

首期可以将 `web-api`、`watcher`、`worker`、`scheduler` 合并为一个容器内的四个进程，降低部署复杂度；任务量增大后再拆分为多个服务。

## 核心组件

### 扫描器

扫描器定时遍历相册目录，建立或更新本地资产台账：

- 记录相对路径、文件名、大小、修改时间、inode、MIME 类型。
- 对新增和疑似修改文件计算内容哈希。
- 识别 HEIC/JPEG 与 MOV 的 Live Photo 候选。
- 与现有 `gotohp` 台账做只读比对，标记上传状态。

### 文件监听器

监听器只负责把事件写入持久化队列，不直接触发上传：

- 新建：等待文件写入稳定后进入扫描队列。
- 修改：比较大小、mtime、哈希后进入处理队列。
- 改名/移动：通过内容哈希和相邻时间关联为同一资产。
- 删除：写入本地墓碑，默认不触发远端删除。

监听器可能漏事件，因此每小时和每日必须执行全量扫描兜底。

### 资产台账

SQLite 存储每个本地资产、远端记录、任务历史与事件：

- 本地资产：路径、哈希、大小、mtime、媒体类型、配对关系。
- 上传状态：`pending`、`uploaded`、`failed`、`skipped`、`missing`、`conflict`。
- 远端信息：远端 ID、上传时间、远端校验值、最近核对时间。
- 运维信息：重试次数、错误原因、锁定状态、审计事件。

### 任务队列

所有写入性操作都进入 SQLite 持久化队列：

- 幂等键：`operation + content_hash + local_path` 或 `asset_id + operation`。
- 任务状态：`queued`、`running`、`succeeded`、`failed`、`cancelled`。
- 单个资产同时只允许一个写入任务。
- 失败采用指数退避重试，并保留错误现场。

### Web 监控台

页面结构：

- 总览：总数、已上传、未上传、失败、待配对、队列长度、最近成功时间。
- 照片清单：缩略图占位、文件名、目录、拍摄时间、状态、远端时间。
- 详情页：本地与远端信息、任务历史、错误详情、重试按钮。
- 筛选：状态、目录、年份、月份、媒体类型、Live Photo 配对状态。
- 运维页：扫描状态、磁盘容量、日志、配置、备份状态。

## 现有 GotoHP 接入

已确认 NAS 上存在以下文件：

```text
/var/services/homes/<user>/gotohp-upload.sh
/var/services/homes/<user>/gotohp-upload.log
/var/services/homes/<user>/.local/state/gotohp/upload-status.json
/var/services/homes/<user>/.local/state/gotohp/upload-ledger.json
/var/services/homes/<user>/.local/state/gotohp/upload-ledger-journal.jsonl
/var/services/homes/<user>/.local/state/gotohp/upload-review.tsv
/var/services/homes/<user>/GOTOHP-RECOVERY.md
```

阶段 0 只读取 `upload-status.json`、`upload-ledger.json`、`upload-review.tsv` 和日志，不写入这些文件，不修改 DSM 任务计划。

读取时先复制状态文件到监控服务自己的 `/work/snapshots/`，解析复制后的快照，避免读到任务写入一半的内容。页面展示“数据截至快照时间”。阶段 0 不调用现有 `gotohp` CLI，不触发重试；重试按钮只展示建议命令，不执行。

## 部署边界

- 媒体目录：阶段 0 和阶段 1 只读挂载；需要执行本地改名时再评估写权限。
- 现有 gotohp 状态目录：始终只读挂载。
- 数据目录：挂载到 `/data`，存放 SQLite、配置和日志。
- 凭据：存放在 DSM 受限权限路径或环境变量，不写入镜像、Git 或日志。
- 网络：仅内网开放；如需外网，必须经过 DSM 反向代理并启用 HTTPS 和访问控制。
- 隐私：缩略图、路径、错误日志和数据库仅授权用户可见，禁止普通 DSM 用户读取。
- 保留：日志与任务错误详情保留 30–90 天，超期归档或清理。


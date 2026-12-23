<div align="center">

# GotoHP Monitor

### 把 NAS 照片原图备份到 Google 相册，也能安全下载回来

[简体中文](README.md) · [English](README_EN.md) · [v0.9.1 更新记录](CHANGELOG.md)

![Go](https://img.shields.io/badge/Go-1.25-00ADD8?style=flat-square)
![Docker](https://img.shields.io/badge/Docker-linux%2Famd64-2496ED?style=flat-square)
![Memory](https://img.shields.io/badge/RAM-~48%20MB-16A34A?style=flat-square)
![License](https://img.shields.io/badge/License-MIT-64748B?style=flat-square)

> 单文件 Go 服务 · SQLite WAL · 内嵌网页控制台 · 源照片只读挂载 · 不删除任何一边的数据

</div>

---

## 为什么用它？

把群晖 / Linux NAS 上的照片原图备份到 Google 相册，最怕三件事：**传错、重复、丢数据**。GotoHP Monitor 以本地图库和云端索引为准，双向核对后再传输：

- **原图上传**：按原始画质上传，自动配对 Live Photo，不压缩、不删源盘。
- **原图下载**：把云端照片多线程下回 NAS，自动去重、绝不覆盖已有文件。
- **断点续传**：上传与下载都支持进度持久化，断网、暂停或重启容器后接着传。
- **双向防回环**：从 Google 下载回来的 `FromGoogle` 目录自动识别为「已在 Google」，不会被重复上传。

---

## 界面一览

| 原图并发上传 | 云端并发下载 |
| :---: | :---: |
| ![概览 · 16 线程原图并发上传](docs/screenshots/overview-upload.jpg) | ![概览 · 16 线程云端并发下载](docs/screenshots/overview-download.jpg) |

<details>
<summary>点击查看三步索引刷新与双向核对界面</summary>

![概览 · 三步索引刷新与双向核对](docs/screenshots/overview-sync.jpg)

</details>

---

## 核心亮点

### 传输安心
- **断点续传**：大文件断网、暂停或重启后从断点继续，不浪费流量。
- **冲突自愈**：遇到 Google 提交冲突自动降并发、错峰重试，Live Photo 独立小批低并发上传。
- **坏图不卡进度**：损坏或空文件自动归入「图库 › 已跳过」并附原因，支持一键恢复待传；换成好文件后自动重新上传。

### 数据安全
- 源相册目录始终 `:ro` 只读挂载，代码中禁止任何删除参数。
- 下载先写隐藏临时文件，完成后原子落盘；同名自动加后缀，绝不覆盖。
- 磁盘剩余空间低于保护阈值（默认 20 GB）自动停止，保护 NAS 存储池。
- 上传与下载严格互斥；`FromGoogle` 默认排除上传，防止回环。

### 用起来省心
- 默认 16 线程并发，页面可实时调速、设置夜间时段，支持跨午夜。
- 新照片自动入队；运行中或暂停时发现新增文件也会动态追加到队尾。
- 自动识别本地重复与 Live Photo，备份百分比按有效文件计算，全部传完显示 **100%**。
- 群晖 Photos 可选联动：解锁「按 NAS 相册分组」、30 秒变动检测与 HEIC 快速缩略图；不配置也能直接使用。
- 响应式网页（桌面 / iPad / 手机）、中英文即时切换、深浅色主题、邮件通知。

---

## 快速开始

### 方式一：Docker Compose（推荐）

```bash
mkdir -p gotohp-monitor/{data,work}
mkdir -p /path/to/Photos/FromGoogle
chown -R 1026:100 gotohp-monitor /path/to/Photos/FromGoogle
```

在 `gotohp-monitor/compose.yaml` 写入（完整示例见 [deploy/compose.yaml](deploy/compose.yaml)）：

```yaml
services:
  gotohp-monitor:
    image: ghcr.io/soravela/gotohp-monitor:0.9.1
    container_name: gotohp-monitor
    restart: unless-stopped
    init: true
    stop_grace_period: 20s
    user: "1026:100"                  # 按宿主机 UID:GID 修改
    environment:
      TZ: Asia/Shanghai
    volumes:
      # 只读挂载要备份的照片目录（可添加多个）
      - /path/to/Photos/Moments:/library/Moments:ro
      - /path/to/Photos/MobileBackup:/library/MobileBackup:ro
      # 云端下载落地目录（唯一可写目录，同时只读挂入图库参与去重）
      - /path/to/Photos/FromGoogle:/download_target:rw
      - /path/to/Photos/FromGoogle:/library/FromGoogle:ro
      # 数据库、加密凭据与缓存
      - ./data:/data
      - ./work:/work
    ports:
      - "8300:8300"
```

启动：

```bash
cd gotohp-monitor && docker compose up -d
```

打开 `http://<NAS_IP>:8300`，设置访问密码后即可使用。

### 方式二：群晖 Container Manager（图形界面）

在 **File Station** 建好 `/docker/gotohp-monitor/data`、`/docker/gotohp-monitor/work` 与 `/Photos/FromGoogle`，然后打开 **Container Manager › 项目 › 新增**，粘贴上方 `compose.yaml` 并替换路径与 `UID:GID` 即可。

### 方式三：源码构建 / 一键脚本

> 源码构建需先准备 `vendor/gotohp-cli`：对上游 `xob0t/gotohp v0.11.1` 应用 `vendor/gotohp-cli-v0.11.1-upload-resume.patch` 后编译（需 Go `1.27.4` 或 `GOTOOLCHAIN=auto`），并用 `vendor/gotohp-cli.sha256` 校验。

```bash
git clone --branch v0.11.1 https://github.com/xob0t/gotohp.git /tmp/gotohp-src
cd /tmp/gotohp-src && git apply /path/to/gotohp-monitor/vendor/gotohp-cli-v0.11.1-upload-resume.patch
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 go build -tags cli -trimpath -buildvcs=false -ldflags="-s -w" -o /path/to/gotohp-monitor/vendor/gotohp-cli .
cd /path/to/gotohp-monitor
chmod +x vendor/gotohp-cli && sha256sum -c vendor/gotohp-cli.sha256
docker buildx build --platform linux/amd64 -t gotohp-monitor:0.9.1 -f backend-go/Dockerfile --load .
```

也可用 [`scripts/init.sh`](scripts/init.sh) 一键生成目录与 `compose.yaml`；`--reset` 可安全清空数据库重新测试（不碰 NAS 照片）。

---

## 使用指南

### 首次配置（4 步）

1. **设置密码**：打开 `http://<NAS_IP>:8300`，设置至少 6 位访问密码（登录保持 30 天）。
2. **配置代理**（如需要）：在 **设置 › 网络** 填写 HTTP / SOCKS5 代理；直连留空即可。
3. **登录 Google**：前往 **设置 › Google 账号**，从 `https://accounts.google.com/EmbeddedSetup` 的 Cookie 中复制 `oauth_token` 粘贴登录。详见 [deployment.md](docs/deployment.md)。
4. **关联群晖 Photos（可选）**：如需按 NAS 相册分组、30 秒变动检测或 HEIC 快速缩略图，在 **设置 › 群晖 Photos** 登录只读 `SYNO.Foto.*` 账号；不登录也能直接上传/下载。

### 日常使用

| 操作 | 说明 |
| :--- | :--- |
| **开始上传 / 开始下载** | 直接点即可；索引过期时会自动先刷新再开传，平时不用手动点「刷新索引」 |
| **刷新索引** | 仅在队列为 0、首次配置，或只想查看差异暂不传输时使用 |
| **上传设置** | 选择目录、相册方式（根目录 / 单相册 / 按 NAS 相册分组）、线程数、包含视频、Live Photo、夜间时段 |
| **下载设置** | 日期范围、按年月 / 平铺目录、线程数、磁盘保护阈值（默认 20 GB） |
| **实时限速** | **设置 › 网络** 上传/下载限速（`MB/s`），运行中即时生效 |
| **图库 › 已跳过** | 集中查看坏图 / 空文件，附原因与一键「恢复待传」 |
| **邮件通知** | 配置 SMTP 后覆盖完成、失败、中止、认证失效与磁盘保护等场景 |

> **要不要登录群晖？** 不登录也能完成全部核心传输与对账；登录仅解锁按相册分组、30 秒轻量变动检测与 HEIC 快速缩略图。详见 [运行模式对比](#运行模式对比)。

### 运行模式对比

| 功能 | 仅挂载 `/library` | 额外配置群晖 Photos |
| :--- | :--- | :--- |
| 目录扫描 / SHA1 去重 / Live Photo 配对 | 支持 | 支持 |
| 原图上传 / 云端下载 / 双向去重 | 支持（根目录 / 单相册） | 额外解锁「按 NAS 相册分组」 |
| 变动检测 | 本地目录巡检（≥ 5 分钟） | `SYNO.Foto.*` API（30 秒） |
| 缩略图 | 本地解码 JPG/PNG/WebP | 群晖预生成（HEIC 更快） |
| 适用环境 | 群晖 / 威联通 / 绿联 / 极空间 / Linux Docker | DSM 7.0+ 安装 Synology Photos |

---

## 常见问题

<details>
<summary>还需要手动点「刷新索引」吗？</summary>

平时不用。直接点 **开始上传 / 开始下载**，系统会自动刷新过期索引并核对清单。只有队列为空、首次配置好，或只想看看有哪些新照片暂不传输时，才需要手动点。

</details>

<details>
<summary>为什么有些文件在「图库 › 已跳过」里？</summary>

通常是坏掉的图片或空文件，Google 拒收，所以系统自动跳过以免反复失败卡住进度。列表里能看到原因，也可以点 **恢复待传**；如果在 NAS 上换成了好文件，下次扫描会自动重传。

</details>

<details>
<summary>为什么圆环显示 100%？</summary>

备份百分比只统计需要上传的有效文件，会自动扣掉「本地重复」「已跳过」和「已忽略」。全部正常照片传完即显示 **100%**。

</details>

<details>
<summary>为什么默认不勾选 FromGoogle？</summary>

`FromGoogle` 是从 Google 下载回来的目录，系统已通过 `_gp_` 后缀、年月同名匹配与下载台账将其识别为「已在 Google」。默认排除上传并二次确认，防止回环重传。

</details>

<details>
<summary>迁移容器要保留什么？</summary>

务必连同 `data/.secret.key` 一起备份 `data/`（Google 凭据与加密的页面设置都依赖它）。也可用 **设置 › 安全 › 初始化容器** 或 `./scripts/init.sh --reset -y` 安全重置，不碰 NAS 照片。

</details>

---

## 兼容性与安全

- **NAS**：适配 DSM 7.0 – 7.2+；`amd64` 镜像采用 `GOAMD64=v2`（无需 AVX2），兼容 Celeron / Ivy Bridge 老机型与新款 Ryzen；常驻内存约 48 MB。
- **安全**：Web 登录密码保护、源目录 `:ro` 只读挂载、凭据加密落盘、日志自动脱敏；绝不删除任何一边的数据。
- **版本更新**：见 [CHANGELOG.md](CHANGELOG.md)（中英双语）。

## 开发与许可

```bash
cd backend-go
gofmt -l . && go vet ./... && go test -count=1 ./...
```

基于 [MIT License](LICENSE) 开源，核心能力依赖 [xob0t/gotohp](https://github.com/xob0t/gotohp) 与 [xob0t/gpmc](https://github.com/xob0t/gpmc)。

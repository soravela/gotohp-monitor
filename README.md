<div align="center">

# GotoHP Monitor v0.9.1

**简体中文** | [English](README_EN.md)

专为群晖 NAS 与自托管 Linux 环境打造的 **Google 相册双向传输与本地对账控制台**

Go 单二进制 · SQLite (WAL) · 内嵌 Web UI · 常驻内存约 **48 MB**

</div>

---

以 **Synology Photos** 索引与只读挂载的本地图库为准，按**原始画质**上传新照片至 Google 相册，并支持多线程安全下载云端照片回 NAS 去重落盘；全程物理只读保护源盘文件，绝不删除任何一边的数据。

## 界面预览

### 概览 · 16 线程原图并发上传
实时展示每路并发进度条、传输速率与剩余时间、与云端下载互斥保护及各挂载目录同步进度。

![概览 · 16 线程原图并发上传](docs/screenshots/overview-upload.jpg)

### 概览 · 16 线程云端并发下载
实时监控多线程云端原图回传 NAS 进度，自动识别 `FromGoogle` 已同步文件。

![概览 · 16 线程云端并发下载](docs/screenshots/overview-download.jpg)

### 概览 · 三步索引刷新与双向核对
本地群晖图库扫描、Google 云端索引拉取与待传/待下清单补算并行推进，双进度条独立可取消。

![概览 · 三步索引刷新与双向核对](docs/screenshots/overview-sync.jpg)

## 核心特性

- **原图上传 & Live Photo 配对**：调用 `gotohp` 按原始画质上传，自动配对同目录同名 `HEIC/JPG + MOV/MP4` 实况照片，无法配对的成员也会作为单文件上传避免被跳过，支持根目录 / 单相册 / 按 NAS 相册分组。
- **动态上传队列**：无论是否开启自动上传，只要任务处于**上传中或暂停中**，后台检测到新增群晖照片并完成增量索引后，自动按 `asset_id` 去重无缝追加到当前任务队尾，进度条与总字节数实时递增。
- **默认 16 线程高速并发 & 互斥保护**：上传与下载均默认 **16 线程**（支持页面 1–16 调节），内置并发 `gpmc` 原图直链预取与本地限速代理；上传和下载严格互斥，支持按小时错峰时段（跨午夜）与实时热调限速（`MB/s`）。
- **SHA1 + 文件名/大小双向兜底对账 & `FromGoogle` 识别**：先按 SHA1 与 `media_key` 精确去重，再对因 Google 重写 EXIF 或重编码导致 SHA1 变化的同文件名、同字节大小照片自动双向标为重复；针对 `FromGoogle` 下载目录额外支持 `_gp_<sha1 或 mediaKey 摘要前 6 位>` 后缀与 `YYYY/MM` 同名匹配、双 SHA1 `download_ledger` 回填及下载目录兜底，即使重装清空数据库，已从 Google 下载的文件仍准确显示 100%「已在 Google」，防止回环重传或重复下载。
- **防回环保护 & 秒级范围切换**：云端下载目录（默认 `FromGoogle`）默认排除上传且勾选前二次弹窗确认；切换已计算过哈希的目录实时秒级生效，无需整库重算。
- **群晖 Photos 原生协同（可选增强）**：不登录群晖即可完成本地挂载目录扫描、SHA1 去重、Live Photo 配对、上传与下载；额外配置只读 `SYNO.Foto.*` 账号后解锁：① 按 NAS 相册分组上传 ② 30 秒轻量 API 变动检测（无账号时自动降级为 `≥ 5 分钟` 本地目录巡检） ③ 群晖 HEIC 快速缩略图。
- **多端响应式 UI · 主题与无刷新双语**：适配桌面宽屏侧栏、iPad 紧凑图标栏（三步索引管道横向排列）与手机底部标签栏（卡片式表格与居中弹窗），索引刷新期间切换页面不阻塞；自动适配浏览器语言与系统外观，支持在 **设置 › 外观与语言** 原地无刷新切换 `中文 / English` 及主题（`跟随系统 / 浅色 / 深色`），登录页亦保留语言切换。
- **硬盘与系统安全**：
  - 源相册目录一律 `:ro` 只读挂载，代码中严格禁止一切云端/本地删除参数；
  - 下载仅写入专用目录，先下入隐藏临时文件、校验完原子硬链接落盘，同名自动加 `_gp_<sha1 或 mediaKey 摘要前 6 位>` 后缀绝不覆盖；
  - 写入前实时探测磁盘剩余空间（默认 **20 GB** 阈值）低余量即自动熔断暂停，并配合 Linux `POSIX_FADV_DONTNEED` 释放页缓存防止内存膨胀；
  - SQLite 安全落盘，断电或重启容器后会自动恢复状态；**上传与下载均支持断点续传**，断网、暂停或重启后接着传，不浪费流量；遇到临时冲突自动降速重试，启动时自动清理无用临时文件；
  - 支持控制台「初始化容器」，可自动中止并等待进行中的本地/云端索引扫描后安全清空索引、记录与凭据，绝不触碰 NAS 磁盘上的任何照片文件。
- **Apple 风格响应式邮件通知**：覆盖通道测试、上传/下载完成、部分失败（附失败明细）、任务中止、Google 认证失效与磁盘保护共 9 种通知，自适应浅色/深色模式与手机 2×2 等高排版，支持免打扰时段与代理发信。

---

## 快速部署（3 种方式）

### 方式一：Docker Compose 拉取镜像（推荐）

准备宿主机目录（建议提前建好并设置属主，避免 Docker 以 `root` 自动创建导致无权限写入）：

```bash
mkdir -p gotohp-monitor/{data/backups,data/import,data/gotohp,work}
mkdir -p /path/to/Photos/FromGoogle
chown -R 1026:100 gotohp-monitor /path/to/Photos/FromGoogle
```

在 `gotohp-monitor/compose.yaml` 写入以下配置（完整示例见 [deploy/compose.yaml](deploy/compose.yaml)）：

```yaml
services:
  gotohp-monitor:
    image: ghcr.io/soravela/gotohp-monitor:0.9.1
    container_name: gotohp-monitor
    restart: unless-stopped
    init: true
    stop_grace_period: 20s
    user: "1026:100"                  # 按宿主机 UID:GID 修改（群晖首个管理员通常为 1026:100）
    environment:
      TZ: Asia/Shanghai
    volumes:
      # 1. 要备份的照片目录（全部 :ro 只读挂载，支持任意多个）
      - /path/to/Photos/Moments:/library/Moments:ro
      - /path/to/Photos/MobileBackup:/library/MobileBackup:ro
      # 2. 云端下载落地目录（唯一 :rw 可写目录，同时只读挂入图库参与去重）
      - /path/to/Photos/FromGoogle:/download_target:rw
      - /path/to/Photos/FromGoogle:/library/FromGoogle:ro
      # 3. 数据库、加密凭据与缓存
      - ./data:/data
      - ./work:/work
    ports:
      - "8300:8300"
```

启动服务：

```bash
cd gotohp-monitor && docker compose up -d
```

浏览器打开 `http://<NAS_IP>:8300`，首次访问设置控制台登录密码，随后在「设置」页配置代理（如需）、登录 Google 账号、连接群晖 Photos，回到「概览」点击「刷新索引」即可开始使用。

---

### 方式二：群晖 Container Manager 图形界面（零命令行）

1. 在群晖 **File Station** 中提前建好 `/docker/gotohp-monitor/data`、`/docker/gotohp-monitor/work` 与 `/Photos/FromGoogle`；
2. 打开 **Container Manager › 项目 › 新增**；
3. 复制上方 `compose.yaml` 内容并把路径与 `UID:GID` 替换为你的实际目录和用户权限；
4. 点击下一步完成启动，浏览器访问 `http://<群晖IP>:8300`。

---

### 方式三：源码构建 / 一键初始化脚本

> 源码构建需准备兼容 `--events-jsonl` 且带分块断点续传补丁的 `gotohp-cli` 二进制并放置于 `vendor/gotohp-cli`。补丁保存在 `vendor/gotohp-cli-v0.11.1-upload-resume.patch`，可对上游 `xob0t/gotohp` `v0.11.1` 应用后构建并校验（上游 `go.mod` 要求 Go `1.27.4` 或开启 `GOTOOLCHAIN=auto`）：

```bash
git clone --branch v0.11.1 https://github.com/xob0t/gotohp.git /tmp/gotohp-src
cd /tmp/gotohp-src && git apply /path/to/gotohp-monitor/vendor/gotohp-cli-v0.11.1-upload-resume.patch
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 go build -tags cli -trimpath -buildvcs=false -ldflags="-s -w" -o /path/to/gotohp-monitor/vendor/gotohp-cli .
cd /path/to/gotohp-monitor
chmod +x vendor/gotohp-cli
sha256sum -c vendor/gotohp-cli.sha256   # macOS 可用: shasum -a 256 -c vendor/gotohp-cli.sha256

# 1. 构建 amd64 镜像（GOAMD64=v2 兼容老款 Intel 群晖）
docker buildx build --platform linux/amd64 -t gotohp-monitor:0.9.1 -f backend-go/Dockerfile --load .

# 2. 使用一键脚本生成目录与 compose.yaml 并启动（省略 --image 则默认拉取 GHCR 预构建镜像）
chmod +x scripts/init.sh
./scripts/init.sh --dir ./gotohp-monitor --photos /path/to/Photos --image gotohp-monitor:0.9.1 --puid 1026 --pgid 100
```

`scripts/init.sh` 也支持单独重置数据（`--reset`，可选 `--wipe-auth` 连同登录凭据一并清空）。

---

## 运行模式说明（无需群晖 vs 关联群晖）

项目所有核心传输与对账能力均基于 Docker 挂载的 `/library` 目录完成，**群晖 Photos 账号属于可选增强**：

| 功能模块 | 仅挂载 `/library`（不登录群晖，开箱即用） | 额外配置「群晖 Photos」（可选增强） |
| :--- | :--- | :--- |
| 目录扫描 / SHA1 去重 / Live Photo 配对 | **支持**（直扫挂载目录） | **支持**（磁盘扫描 + 同步读取 NAS 元数据） |
| 原图上传 / 云端下载 / 双向兜底去重 | **支持**（根目录 / 单相册） | **额外解锁**：**按 NAS 相册分组上传** |
| 自动检测新增照片与自动上传 | **支持**（本地目录轻量巡检，最小间隔自动限制为 `5 分钟`） | **升级**：走 `SYNO.Foto.*` 指纹 API（支持 `30 秒` 实时触发且更省硬盘） |
| 图库缩略图预览 | 本地解码 JPG/PNG/WebP | **升级**：优先使用群晖预生成缩略图（**HEIC 更快更完整**） |
| 适用环境 | 群晖 DSM / 威联通 / 绿联 / 极空间 / 通用 Linux Docker | 群晖 DSM 7.0+ 安装了 Synology Photos 的环境 |

---

## 快速入门与使用指导

### 一、首次启动 5 步配置

1. **打开控制台并设置密码 / 语言**
   - 浏览器访问 `http://<NAS_IP>:8300`，首次进入需设置网页访问密码（至少 6 位，登录后 Cookie 会话默认保持 **30 天**）。
   - 界面默认按浏览器语言与系统外观自动适配；可在登录页或 **设置 › 外观与语言** 原地无刷新切换 `中文 / English`（不重载页面、不丢失滚动位置），并可设置 **跟随系统 / 浅色 / 深色** 主题。

2. **配置代理（如网络需要访问 Google）**
   - 前往 **设置 › 网络**，填写 HTTP / SOCKS5 代理地址并测试连通性；直连环境下保持留空即可。

3. **登录 Google 账号（获取 `oauth_token`）**
   - 前往 **设置 › Google 账号**：
     1. 浏览器打开 `https://accounts.google.com/EmbeddedSetup`，登录 Google 账号并点击 **同意（Agree）**；
     2. 打开开发者工具（`F12` / Mac `⌘⌥I`）→ **Application（应用）** → **Cookies** → `https://accounts.google.com`；
     3. 复制 `oauth_token` 的值（通常以 `oauth2_4/` 开头，也支持直接粘贴包含 `androidId=…&Email=…&Token=…` 的完整认证串）填入页面并点击登录。
   - 同一时间仅激活一个 Google 账号；可在同卡片配置 **自动刷新云端索引**（默认 `仅手动刷新`，可选 `1 / 6 / 12 / 24 小时` 自动增量拉取云端）。

4. **关联群晖 Synology Photos（可选增强，不配也可直接上传/下载）**
   - 如需「按 NAS 相册分组」「30 秒轻量变动监听」或「HEIC 快速缩略图」，前往 **设置 › 群晖 Photos**，开启 **启用群晖 Photos**，填写内网地址（如 `http://192.168.1.10:5000`）、群晖账号、密码；若开启了两步验证可填一次性 6 位验证码（登录成功后会自动清空），然后点击 **登录**（登录成功后账号信息会自动锁定，如需修改请先点击 **注销**）。其中「群晖相册」指 Synology Photos 内创建的虚拟相册（非磁盘文件夹），仅在启用群晖 Photos 时显示与同步。
   - 变动自动监听频率可在 **设置 › 本地图库** 的 **检测频率** 中设置：未配群晖时自动以 `≥ 5 分钟` 间隔巡检本地目录；配置群晖后自动切换为群晖 API 探测（支持 `30 秒` 实时检测）。

5. **首次索引与双向核对**
   - 回到 **概览** 页，点击右上角 **刷新索引**。
   - 系统会并行执行：群晖挂载目录扫描与 SHA-1 计算、Google 云端索引拉取、双向核对（`已校验` / `未上传` / `云端独有` / `本地重复`）；两侧进度条提供独立的 **取消** 按钮，且刷新期间可正常切换其他页面不被阻塞。
   - 待两侧索引与哈希计算完成，**待传 / 待下清单** 即解锁，可以开始上传或下载。

### 二、日常使用指南

#### 1. 上传到 Google Photos（上传页）
- **直接点「开始上传」即可**：如果索引不是最新的，系统会先自动刷新再开传。平时不用先手动点「刷新索引」（只有队列为空、首次配置或只想查看差异时才需要手动刷新）。
- **选择上传目录**：勾选要备份的文件夹。`FromGoogle`（云端下载目录）**默认不勾选**，防止下载回来又重复传回去。
- **相册方式**：支持 **直接放根目录**、**全部放进一个相册**、**按 NAS 相册分组**（需要连接群晖 Photos）。
- **并发与过滤**：默认 **16 线程**（`1–16` 可调），可开关 **包含视频**、**Live Photo**（自动配对上传，配对不全也会单文件补传）以及夜间 **上传时段**（支持跨午夜，如 `23:00–07:00`）。
- **断点续传与自动跳过坏图**：大文件断网、暂停或重启后自动接着传；遇到 Google 提交冲突会自动降并发重试。损坏被拒收的文件或 0 字节空文件会自动放进 **图库 › 已跳过**，你可以随时点 **恢复待传**，或者在 NAS 上换成完好文件后系统会自动重传。
- **自动上传与动态追加**：开启 **自动上传** 后新照片会自动入队；上传中或暂停时检测到新照片也会自动加到队尾。

#### 2. 从云端下载原图到 NAS（下载页）
- **直接点「开始下载」即可**：同样会自动先刷新过期索引再开始下载。
- **筛选与目录**：可按 **日期范围** 筛选，支持 **按年月分文件夹（2026/01）** 或 **全部放一层**。
- **断点续传与安全护栏**：支持断线、重启和链接过期后接着下，不会覆盖已有照片，锁文件放在缓存目录里不弄乱你的相册。默认 **16 线程**（`1–16` 可调），磁盘剩余空间低于 **20 GB** 时自动停止保护（设为 `0` 可关闭）；上传和下载不会同时跑，冲突时**上传优先**。

#### 3. 实时限速与硬盘休眠优化（设置页）
- **实时限速**：在 **设置 › 网络** 中可独立设置 **上传限速** 与 **下载限速**（单位 `MB/s`，`0` 为不限速，上限 `500`），保存后**对正在运行中的任务立即生效**，无需暂停或重启。
- **NAS 硬盘休眠建议**：若希望机械硬盘白天正常休眠，可将 **设置 › 本地图库** 的 **检测频率** 设为 `仅手动刷新`（或 `15m` / `30m`），配合 **上传时段 / 下载时段** 把扫描与传输集中在指定夜间窗口。

#### 4. 邮件告警与日志排障
- **邮件通知**：在 **设置 › 邮件通知** 配置 SMTP（支持 SSL 端口 `465` 与 STARTTLS `587`）后，建议先点击 **测试邮件** 验证收信与移动端排版。支持配置 **免打扰时段**，而 **Google 授权失效 / 磁盘空间不足** 等紧急告警会穿透免打扰立即发送。
- **失败定位与日志**：每次传输结束可在任务历史中直接查看本轮 **失败项**；如需进一步排查网络、代理或接口问题，前往 **设置 › 日志**，支持按级别（`信息`/`警告`/`错误`）、模块来源、关键词与 Run ID 过滤，并支持导出或清空日志。

---

## 群晖 NAS 兼容性

- **系统版本**：完整适配 **DSM 7.0 – 7.2+**（Synology Photos 个人空间、两步验证 OTP）；DSM 6.x 或标准 Linux 服务器可跳过群晖配置，直接以本地磁盘目录扫描模式运行。
- **CPU 架构**：`amd64` 编译固定采用 `GOAMD64=v2`（无需 AVX2），全面兼容 Celeron / Ivy Bridge（如 DS918+、DS920+、DS220+、DS3622xs+）及新款 Ryzen 机型；预构建 CI 镜像目前针对 `linux/amd64` 发布（如需 ARM64 需自备对应架构 `gotohp-cli` 本地构建）；常驻内存约 **48 MB**。
- **文件系统与硬盘休眠**：兼容 Btrfs / EXT4 与 SHR / RAID；可将群晖变动检测设为「仅手动刷新」或夜间上传时段运行，平时不唤醒硬盘。

---

## 常见问题（FAQ）

1. **网页登录能保留多久？**
   控制台使用 HttpOnly 会话 Cookie（`gm_session`），单次登录默认保留 **30 天**，重启容器也不会掉登录。
2. **为什么默认取消勾选了 `FromGoogle`？**
   `FromGoogle` 是从 Google 相册下载到本地的落地目录；系统已通过 `_gp_<sha1 或 mediaKey 摘要前 6 位>` 后缀、年月同名匹配与双 SHA1 下载台账自动将其中文件（含 Google 重编码照片及清空数据库后的存量文件）核对为 100%「已在 Google」。为进一步避免误操作回传，新环境仍默认排除该目录，手动勾选时会弹出二次确认提示。
3. **迁移容器时需要注意什么？**
   Google 凭据保存在 `data/gotohp/gotohp.config`（`0600`、`enc:v1` 加密）；群晖密码/OTP、SMTP 授权码与代理密码等页面设置加密存在 SQLite 中。两类数据都依赖 `data/.secret.key`；迁移或备份 `data/` 时务必一并保留 `data/.secret.key`。
4. **如何完全重置重新测试？**
   进入网页「设置 › 安全 › 初始化容器」即可清空全部数据库记录、配置与登录态；也可在宿主机执行 `./scripts/init.sh --reset -y`。两种方式均**不会删除或修改 NAS 照片文件**。
5. **还需要手动点「刷新索引」吗？**
   平时不用，直接点 **开始上传 / 开始下载** 就会自动先刷新索引。只有队列为空、第一次配置好，或者只想看看有哪些新照片暂不传输时，才需要手动点。
6. **「图库 › 已跳过」里是什么文件？**
   一般是坏掉的图片或空文件，Google 会拒收，所以系统自动跳过以免反复失败。列表里能看到原因，也可以点 **恢复待传**；如果在 NAS 上换成了好文件，下次扫描会自动重传。
7. **为什么圆环现在显示 100%？**
   备份百分比只统计需要上传的有效文件，会自动扣掉「本地重复」「已跳过」和「已忽略」。全部正常照片传完就会显示 **100%**。

---

## 版本更新

### v0.9.1（2026-12-23）
- 新增上传与下载断点续传，断网或重启后接着传。
- 坏图和空文件自动归入「图库 › 已跳过」，支持一键恢复待传。
- 优化上传 409 冲突自动降并发重试，并自动补传不完整的 Live Photo。
- 备份百分比扣除重复、跳过和忽略项，全部传完显示 **100%**。
- 修复若干速度显示、进度条、重启告警与英文翻译问题。

详细记录见 [CHANGELOG.md](CHANGELOG.md)。

---

## 本地开发与测试

```bash
cd backend-go
gofmt -l .
go vet ./...
go test -count=1 ./...
go test -race ./internal/alerts ./internal/catalog ./internal/gphotos ./internal/monitor ./internal/transfer ./cmd/server
```

---

## 安全与开源协议

- **安全原则**：开箱即启用 Web 登录密码保护；所有源照片卷 `:ro` 只读挂载；凭据密钥加密存盘且日志自动脱敏。
- 本项目基于 [MIT License](LICENSE) 开源。
- 核心上传与云端索引能力依赖以下优秀的 MIT 开源项目：
  - [xob0t/gotohp](https://github.com/xob0t/gotohp)
  - [xob0t/gpmc](https://github.com/xob0t/gpmc)

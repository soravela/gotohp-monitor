# 部署（v0.9.1）

目录：`/path/to/gotohp-monitor/`（`compose.yaml`、`data/`、`work/`）。

1. 拉取已发布镜像（推荐）：`docker pull ghcr.io/soravela/gotohp-monitor:0.9.1`。
   若需本机构建，请对上游 `xob0t/gotohp` `v0.11.1` 应用 `vendor/gotohp-cli-v0.11.1-upload-resume.patch` 编译 `vendor/gotohp-cli`（需 Go `1.27.4` 或 `GOTOOLCHAIN=auto`）并用 `vendor/gotohp-cli.sha256` 校验，再执行
   `docker buildx build --platform linux/amd64 -t gotohp-monitor:0.9.1 -f backend-go/Dockerfile --load .`，
   同时把 `deploy/compose.yaml` 的 `image:` 改为 `gotohp-monitor:0.9.1`。
2. 复制 [`deploy/compose.yaml`](../deploy/compose.yaml)，`cd` 到该目录后执行 `docker compose up -d`。
3. 打开 `http://<NAS_IP>:8300`，首次访问设置访问密码；在「设置 › 群晖 Photos」填地址 / 账号 / 密码并点「登录」，随后在「设置 › 本地图库」点「立即同步群晖索引」。

数据来源：扫描 `/library/*` 本地媒体并与群晖 `SYNO.Foto.*` 接口对齐相册索引，绝不改动或删除 NAS 源盘文件。

增删相册：改 `compose.yaml` 的 volumes（`...:/library/<名字>:ro`）后 `docker compose up -d`，再在「上传 › 上传目录」勾选。

云端下载：只能写入 `/download_target`（compose 里对应 `Photos/FromGoogle`），并同时以 `:ro` 挂到 `/library/FromGoogle`。同名文件绝不覆盖，会自动加 `_gp_<sha1 或 mediaKey 摘要前 6 位>` 后缀。

凭据：Google 凭据在 `data/gotohp/gotohp.config`（`0600`、`enc:v1` 加密），只通过页面「设置 › Google 账号」管理；群晖密码 / 两步验证码 / 邮箱授权码 / 代理密码加密存在 SQLite 里。两类数据都依赖 `data/.secret.key`（可用 `SECRET_KEY` 覆盖），日志自动脱敏。

备份：迁移或恢复 `data/` 时必须连 `data/.secret.key` 一起保留（或用 `SECRET_KEY` 环境变量固定密钥），否则已加密的群晖密码 / 两步验证码 / 邮箱授权码无法解密，只能重新填写。

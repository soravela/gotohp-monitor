#!/usr/bin/env bash
# GotoHP Monitor v0.9.1 一键初始化 / 部署 / 清库重置脚本
# 适用于群晖 NAS 及标准 Linux Docker 环境。
#
# 用法示例：
#   1) 一键初始化并启动：
#      ./scripts/init.sh --photos /path/to/Photos
#   2) 指定部署目录与权限 UID:GID：
#      ./scripts/init.sh --dir /path/to/gotohp-monitor --photos /path/to/Photos --puid 1026 --pgid 100
#   3) 清空数据库与缓存重新初始化（保留 Google 登录凭据）：
#      ./scripts/init.sh --reset -y
#   4) 彻底清空所有数据（含 Google 登录凭据）：
#      ./scripts/init.sh --reset --wipe-auth -y

set -euo pipefail

export PATH="/usr/local/bin:${PATH}"

APP_DIR="${APP_DIR:-./gotohp-monitor}"
PHOTOS_DIR="${PHOTOS_DIR:-/path/to/Photos}"
IMAGE="${IMAGE:-ghcr.io/soravela/gotohp-monitor:0.9.1}"
PORT="${PORT:-8300}"
PUID="${PUID:-1026}"
PGID="${PGID:-100}"
TZ_NAME="${TZ_NAME:-Asia/Shanghai}"
DOWNLOAD_MOUNT="${DOWNLOAD_MOUNT:-FromGoogle}"

FORCE_COMPOSE=0
DO_RESET=0
WIPE_AUTH=0
YES=0

usage() {
  cat <<'EOF'
GotoHP Monitor v0.9.1 一键初始化脚本

参数：
  --dir <path>             部署目录，默认 ./gotohp-monitor
  --photos <path>          相册根目录，默认 /path/to/Photos
  --image <name:tag>       Docker 镜像名，默认 ghcr.io/soravela/gotohp-monitor:0.9.1
  --port <port>            Web 端口，默认 8300
  --puid <uid>             运行用户 UID，默认 1026
  --pgid <gid>             运行用户组 GID，默认 100
  --download-mount <name>  云端下载目录名，默认 FromGoogle
  --force-compose          强制重新生成 compose.yaml（覆盖已有配置）
  --reset                  停止容器并清空数据库/缓存后重建（默认保留登录凭据）
  --wipe-auth              与 --reset 联用，连同 Google/Web 登录凭据一并清空
  -y, --yes                跳过重置确认提示
  -h, --help               显示帮助
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dir) APP_DIR="$2"; shift 2 ;;
    --photos) PHOTOS_DIR="$2"; shift 2 ;;
    --image) IMAGE="$2"; shift 2 ;;
    --port) PORT="$2"; shift 2 ;;
    --puid) PUID="$2"; shift 2 ;;
    --pgid) PGID="$2"; shift 2 ;;
    --download-mount) DOWNLOAD_MOUNT="$2"; shift 2 ;;
    --force-compose) FORCE_COMPOSE=1; shift ;;
    --reset) DO_RESET=1; shift ;;
    --wipe-auth) WIPE_AUTH=1; shift ;;
    -y|--yes) YES=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "未知参数：$1" >&2; usage; exit 1 ;;
  esac
done

log() { printf '\033[1;34m[init]\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[warn]\033[0m %s\n' "$*"; }
err() { printf '\033[1;31m[err]\033[0m %s\n' "$*" >&2; }

if ! command -v docker >/dev/null 2>&1; then
  err "未找到 docker 命令，请确认已安装 Container Manager / Docker 并将其加入 PATH。"
  exit 1
fi
if ! docker compose version >/dev/null 2>&1; then
  err "当前环境不支持 docker compose 插件。"
  exit 1
fi
if ! docker image inspect "${IMAGE}" >/dev/null 2>&1; then
  log "本地未发现镜像 ${IMAGE}，尝试拉取..."
  docker pull "${IMAGE}" || { err "拉取或查找镜像 ${IMAGE} 失败，请确认镜像名称或先构建本地镜像。"; exit 1; }
fi

log "准备目录结构：${APP_DIR}"
mkdir -p \
  "${APP_DIR}/data/backups" \
  "${APP_DIR}/data/import" \
  "${APP_DIR}/data/gotohp" \
  "${APP_DIR}/work"

if [[ "${DO_RESET}" -eq 1 ]]; then
  if [[ "${YES}" -ne 1 ]]; then
    printf "确认清空 %s 下的数据库与缓存并重新初始化？" "${APP_DIR}"
    if [[ "${WIPE_AUTH}" -eq 1 ]]; then
      printf "（含登录凭据！）"
    fi
    printf " [y/N] "
    read -r ans
    case "${ans}" in
      y|Y|yes|YES) ;;
      *) echo "已取消"; exit 0 ;;
    esac
  fi
  if docker ps -a --format '{{.Names}}' | grep -qx 'gotohp-monitor'; then
    log "停止旧容器 gotohp-monitor..."
    docker stop gotohp-monitor >/dev/null || true
    docker rm gotohp-monitor >/dev/null || true
  fi
  log "清理数据库与临时缓存..."
  rm -f "${APP_DIR}"/data/monitor*.db* "${APP_DIR}"/data/*.db*
  rm -rf "${APP_DIR}"/work/*
  if [[ "${WIPE_AUTH}" -eq 1 ]]; then
    warn "清空 Google / 页面认证凭据..."
    rm -rf "${APP_DIR}"/data/gotohp/* "${APP_DIR}"/data/gphotos* "${APP_DIR}"/data/.auth*
  fi
fi

COMPOSE_FILE="${APP_DIR}/compose.yaml"
if [[ ! -f "${COMPOSE_FILE}" || "${FORCE_COMPOSE}" -eq 1 ]]; then
  log "准备云端下载挂载目录：${PHOTOS_DIR}/${DOWNLOAD_MOUNT}"
  mkdir -p "${PHOTOS_DIR}/${DOWNLOAD_MOUNT}"
  log "生成 ${COMPOSE_FILE}..."
  LIBRARY_VOLUMES=""
  if [[ -d "${PHOTOS_DIR}" ]]; then
    while IFS= read -r dir_name; do
      [[ -z "${dir_name}" ]] && continue
      case "${dir_name}" in
        "@eaDir"|"#recycle"|"#snapshot"|".@__thumb"|"@SynoResource"|".SynologyWorkingDirectory"|"@Recently-Snapshot"|.*|"${DOWNLOAD_MOUNT}")
          continue ;;
      esac
      LIBRARY_VOLUMES="${LIBRARY_VOLUMES}      - ${PHOTOS_DIR}/${dir_name}:/library/${dir_name}:ro\n"
    done < <(find "${PHOTOS_DIR}" -mindepth 1 -maxdepth 1 -type d -exec basename {} \; | sort)
  fi
  if [[ -z "${LIBRARY_VOLUMES}" ]]; then
    for def_dir in Moments MobileBackup PhotoLibrary; do
      mkdir -p "${PHOTOS_DIR}/${def_dir}"
      LIBRARY_VOLUMES="${LIBRARY_VOLUMES}      - ${PHOTOS_DIR}/${def_dir}:/library/${def_dir}:ro\n"
    done
  fi

  cat > "${COMPOSE_FILE}" <<EOF
# 由 scripts/init.sh 自动生成
services:
  gotohp-monitor:
    image: ${IMAGE}
    container_name: gotohp-monitor
    restart: unless-stopped
    init: true
    stop_grace_period: 20s
    user: "${PUID}:${PGID}"
    environment:
      TZ: ${TZ_NAME}
      DOWNLOAD_MOUNT: ${DOWNLOAD_MOUNT}
    volumes:
$(printf '%b' "${LIBRARY_VOLUMES}")      - ${PHOTOS_DIR}/${DOWNLOAD_MOUNT}:/download_target:rw
      - ${PHOTOS_DIR}/${DOWNLOAD_MOUNT}:/library/${DOWNLOAD_MOUNT}:ro
      - ./data:/data
      - ./work:/work
    ports:
      - "${PORT}:8300"
EOF
else
  log "保留现有 ${COMPOSE_FILE}（如需覆盖请追加 --force-compose）"
fi

chmod -R u+rwX "${APP_DIR}/data" "${APP_DIR}/work" 2>/dev/null || true
chown -R "${PUID}:${PGID}" "${APP_DIR}/data" "${APP_DIR}/work" "${PHOTOS_DIR}/${DOWNLOAD_MOUNT}" 2>/dev/null || true

log "启动容器..."
(cd "${APP_DIR}" && docker compose up -d --force-recreate)

log "等待服务健康检查 http://127.0.0.1:${PORT}/api/health ..."
ok=0
for _ in $(seq 1 20); do
  if command -v curl >/dev/null 2>&1; then
    if curl -fsS "http://127.0.0.1:${PORT}/api/health" >/dev/null 2>&1; then
      ok=1; break
    fi
  elif command -v wget >/dev/null 2>&1; then
    if wget -q -O /dev/null "http://127.0.0.1:${PORT}/api/health" 2>/dev/null; then
      ok=1; break
    fi
  fi
  sleep 1
done

if [[ "${ok}" -eq 1 ]]; then
  log "初始化完成，服务已就绪：http://localhost:${PORT}/"
  docker logs --tail 5 gotohp-monitor || true
else
  warn "服务启动中或健康检查超时，请检查日志：docker logs -f gotohp-monitor"
  exit 1
fi

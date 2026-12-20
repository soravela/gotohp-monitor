#!/bin/sh
# 只读探查 NAS：只查看、不修改任何文件，不使用 sudo。
# 用法（在项目根目录执行）：sh scripts/nas-probe.sh [ssh-host-alias-or-user@host]
# 默认 SSH 别名 nas；结果写到 tmp/nas-probe.txt，凭据类字段会自动打码。
set -u
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
OUT="$ROOT/tmp/nas-probe.txt"
mkdir -p "$ROOT/tmp"

SSH_HOST="${1:-nas}"
if ! ssh -o BatchMode=yes -o ConnectTimeout=8 "$SSH_HOST" true >/dev/null 2>&1; then
  echo "无法连接 SSH 主机 $SSH_HOST（请在 ~/.ssh/config 配置别名或传入主机参数）" >&2
  exit 1
fi
ssh -o ConnectTimeout=8 "$SSH_HOST" 'sh -s' <<'EOF' 2>&1 \
  | LC_ALL=C sed -E 's/(androidId=|auth_data=|GP_AUTH_DATA=|[Tt]oken=|[Pp]assword=|[Ss]ecret=)[^[:space:]"]*/\1***REDACTED***/g' \
  > "$OUT"
echo '== who =='; id; hostname; uname -m
grep -E 'productversion|buildnumber|smallfixnumber' /etc.defaults/VERSION 2>/dev/null

echo; echo '== home =='; ls -la ~ 2>&1 | head -50

echo; echo '== gotohp state / config (仅列目录) =='
ls -la ~/.local/state/gotohp 2>&1 | head -30
ls -la ~/.config/gotohp 2>&1 | head -10

echo; echo '== gotohp binaries =='
# 只执行 ELF 可执行文件，绝不执行 .py/.pyc/.sh 等脚本
BINS=""
for f in $( (command -v gotohp gotohp-cli; find ~ /usr/local/bin /opt -maxdepth 4 -type f -iname '*gotohp*' 2>/dev/null) | sort -u); do
  case "$f" in *.py|*.pyc|*.sh|*.log|*.md|*.json|*.jsonl|*.tsv|*.config|*.repaired) continue;; esac
  [ "$(head -c 4 "$f" 2>/dev/null | od -An -c | tr -d ' ')" = '177ELF' ] && BINS="$BINS $f"
done
echo "$BINS"
for b in $BINS; do
  [ -x "$b" ] || continue
  echo "--- $b version"; "$b" version 2>&1 | head -5
  echo "--- $b upload --help"; "$b" upload --help 2>&1 | head -80
done

echo; echo '== upload script =='; sed -n '1,200p' ~/gotohp-upload.sh 2>&1
echo; echo '== recovery doc =='; sed -n '1,80p' ~/GOTOHP-RECOVERY.md 2>&1
echo; echo '== log tail =='; tail -n 30 ~/gotohp-upload.log 2>&1

S=~/.local/state/gotohp
echo; echo '== upload-status.json (前 2000 字节) =='; head -c 2000 "$S/upload-status.json" 2>&1; echo
echo; echo '== upload-ledger.json (前 1500 字节) =='; head -c 1500 "$S/upload-ledger.json" 2>&1; echo
echo; echo '== journal / review 行数 =='; wc -l "$S/upload-ledger-journal.jsonl" "$S/upload-review.tsv" 2>&1

echo; echo '== crontab (gotohp 相关) =='; grep -i gotohp /etc/crontab 2>&1 | head -20

echo; echo '== volumes =='; df -h 2>/dev/null | grep -E 'Filesystem|volume'
ls -la /volume1 2>&1 | head -50

echo; echo '== 可能的相册目录 =='
for d in /volume1/photo /volume1/Photos /volume1/homes/$(id -un)/Photos ~/Photos; do
  [ -d "$d" ] || continue
  echo "--- $d"; ls "$d" 2>&1 | head -40
  echo "files: $(find "$d" -type f 2>/dev/null | wc -l)"
  du -sh "$d" 2>/dev/null
done

echo; echo '== docker / container manager =='
ls /var/packages 2>/dev/null | grep -i -E 'docker|container'
command -v docker; docker version --format '{{.Server.Version}}' 2>&1 | head -3
echo; echo '== done =='
EOF

echo "done: ${OUT} ($(wc -l < "${OUT}") lines)"

#!/usr/bin/env bash
# Full verification suite for the Go v2.0 backend.
set -uo pipefail
cd "$(dirname "$0")/.."
ROOT=$(cd .. && pwd)
export PATH="${HOME}/.local/go/bin:$PATH"
export GOPATH=${GOPATH:-$HOME/.local/gopath}
export GOPROXY=${GOPROXY:-https://goproxy.cn,direct}
fail=0
step() { echo; echo "=== $1 ==="; }

step "go vet"
go vet ./... || fail=1

step "gofmt check"
unformatted=$(gofmt -l . | grep -v '^parity$' || true)
if [ -n "$unformatted" ]; then echo "unformatted files:"; echo "$unformatted"; fail=1; else echo "all formatted"; fi

step "unit tests"
go test ./... || fail=1

step "cross-language parity (Go vs Python reference)"
go build -o parity ./cmd/parity || fail=1
"$ROOT/.venv/bin/python" scripts/parity.py || fail=1

step "cross compile GOAMD64=v2"
GOOS=linux GOARCH=amd64 GOAMD64=v2 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /tmp/gotohp-v2-final ./cmd/server || fail=1
file /tmp/gotohp-v2-final

step "server smoke + frontend contract"
go build -o /tmp/gotohp-v2-local ./cmd/server || fail=1
pkill -f gotohp-v2-local >/dev/null 2>&1
sleep 1
rm -rf /tmp/gotohp-v2-verify && mkdir -p /tmp/gotohp-v2-verify/library/Photos/Sub
head -c 300000 /dev/urandom > /tmp/gotohp-v2-verify/library/Photos/a.jpg
head -c 150000 /dev/urandom > /tmp/gotohp-v2-verify/library/Photos/Sub/b.jpg
DATA_DIR=/tmp/gotohp-v2-verify AUTH_ENABLED=false LIBRARY_ROOT=/tmp/gotohp-v2-verify/library BACKGROUND_TASKS=false \
  /tmp/gotohp-v2-local > /tmp/gotohp-v2-verify.log 2>&1 &
SRV=$!
sleep 2
# warm the overview cache (the server pre-warms it, but give the refresher a tick)
curl -fsS -o /dev/null http://127.0.0.1:8300/api/overview || true
sleep 1
BASE=http://127.0.0.1:8300 bash scripts/smoke.sh || fail=1
BASE=http://127.0.0.1:8300 bash scripts/contract.sh || fail=1

step "UI verification (playwright)"
if [ -d /tmp/ui-check/node_modules/playwright ]; then
  cp scripts/ui_check.mjs /tmp/ui-check/ 2>/dev/null || true
  ( cd /tmp/ui-check && node ui_check.mjs http://127.0.0.1:8300 "${UI_COOKIE:-}" ) || fail=1
  # The refresh button must show 「正在刷新…」 while it runs and go back to
  # 「刷新索引」 afterwards.
  cp scripts/refresh_check.mjs /tmp/ui-check/ 2>/dev/null || true
  ( cd /tmp/ui-check && node refresh_check.mjs http://127.0.0.1:8300 "${UI_COOKIE:-}" ) || fail=1
else
  echo "skipped (playwright not installed)"
fi

kill $SRV >/dev/null 2>&1

echo
if [ "$fail" = 0 ]; then echo "VERIFICATION SUITE PASSED"; else echo "VERIFICATION SUITE FAILED"; fi
exit $fail

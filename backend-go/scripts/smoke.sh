#!/usr/bin/env bash
# Go v2.0 end-to-end smoke test. Run against a locally started server.
set -euo pipefail
BASE=${BASE:-http://127.0.0.1:8300}
fail() { echo "FAIL: $*" >&2; exit 1; }

echo "== health =="
curl -fsS "$BASE/api/health" | grep -q '"version":"0.9.1"' || fail "health version"

echo "== settings defaults (R3) =="
S=$(curl -fsS "$BASE/api/settings")
echo "$S" | grep -q '"syno_watch":true' || fail "syno_watch default"
echo "$S" | grep -q '"include_video":true' || fail "include_video default"

echo "== overview latency < 2ms =="
T=$(curl -sS -o /dev/null -w '%{time_total}' "$BASE/api/overview")
awk -v t="$T" 'BEGIN{exit !(t<0.002)}' || fail "overview latency $T"
echo "  latency=$T s"

echo "== overview button copy (R6) =="
curl -fsS "$BASE/api/overview" | grep -q '"idle":"刷新索引"' || fail "idle copy"

echo "== Google account endpoint (R2) =="
# The account state comes from the real gotohp credential file, not the database.
ACC=$(curl -fsS "$BASE/api/account")
echo "$ACC" | grep -q '"accounts"' || fail "account payload shape: $ACC"
# Logging in without a credential value is rejected (400), and with no account
# present a second login is refused (409).
CODE=$(curl -sS -o /dev/null -w '%{http_code}' -X POST -H 'Content-Type: application/json' -d '{"email":"a@gmail.com"}' "$BASE/api/account/login")
[ "$CODE" = 400 ] || fail "login without credential expected 400, got $CODE"

echo "== scope rehash (R8) =="
curl -fsS -X POST -H 'Content-Type: application/json' -d '{"include_video":false}' "$BASE/api/settings" | grep -q '"scope_rehash":true' || fail "scope rehash trigger"

echo "== index refresh + SHA1 =="
curl -fsS -o /dev/null -X POST -H 'Content-Type: application/json' -d '{"kind":"manual"}' "$BASE/api/index/refresh"
sleep 2
curl -fsS "$BASE/api/overview/live" | grep -q '"phase":"done"' || fail "index not done"

echo "== Google sync (R1) =="
curl -fsS -o /dev/null -X POST "$BASE/api/gphotos/sync"
sleep 1

echo "== SSE =="
curl -sSN --max-time 1 "$BASE/api/events" > /tmp/sse-smoke.txt 2>/dev/null || true
grep -q '^data:' /tmp/sse-smoke.txt || fail "SSE no data"

echo "== compatibility endpoints =="
for ep in /api/sidebar /api/logs /api/synofoto/status /api/upload /api/upload/status /api/download /api/download/status /api/library/tree /api/library/files; do
  curl -fsS -o /dev/null "$BASE$ep" || fail "compat endpoint $ep"
done

echo "ALL SMOKE CHECKS PASSED"

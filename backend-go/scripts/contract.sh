#!/usr/bin/env bash
# Verify the Go backend serves every endpoint the v1.2 frontend calls, with the
# shape the frontend expects. Run against a live server.
set -uo pipefail
BASE=${BASE:-http://127.0.0.1:8300}
COOKIE=${COOKIE:-}
fail=0
check() { # path expected_substring
  local path="$1" want="$2" body
  body=$(curl -fsS ${COOKIE:+-H "Cookie: $COOKIE"} "$BASE$path" 2>/dev/null || echo "__FAIL__")
  if [ "$body" = "__FAIL__" ]; then
    echo "  [ERR] $path -> request failed"; fail=1; return
  fi
  if echo "$body" | grep -q "$want"; then
    echo "  [ OK ] $path"
  else
    echo "  [ERR] $path -> missing '$want' in: $(echo "$body" | head -c 160)"; fail=1
  fi
}
checkpost() {
  local path="$1" body="$2" want="$3" out
  out=$(curl -fsS -X POST -H 'Content-Type: application/json' ${COOKIE:+-H "Cookie: $COOKIE"} -d "$body" "$BASE$path" 2>/dev/null || echo "__FAIL__")
  if [ "$out" = "__FAIL__" ]; then echo "  [ERR] POST $path -> failed"; fail=1; return; fi
  if echo "$out" | grep -q "$want"; then echo "  [ OK ] POST $path"
  else echo "  [ERR] POST $path -> missing '$want': $(echo "$out"|head -c 160)"; fail=1; fi
}

echo "== frontend contract checks =="
check "/api/overview" '"mounts"'
check "/api/overview" '"library"'
check "/api/overview" '"upload"'
check "/api/overview" '"syno"'
check "/api/overview" '"readiness"'
check "/api/overview" '"download"'
check "/api/overview" '"account"'
check "/api/overview" '"safety"'
check "/api/overview" '"logs_24h"'
check "/api/overview" '"action_label"'
check "/api/overview/live" '"syno"'
check "/api/overview/live" '"download_progress"'
check "/api/overview/live" '"upload"'
check "/api/upload" '"queue"'
check "/api/upload" '"album_locked"'
check "/api/upload" '"readiness"'
check "/api/upload/status" '"status"'
check "/api/download" '"collision_copy"'
check "/api/download" '"settings"'
check "/api/download/status" '"summary"'
check "/api/download/items" '"items"'
check "/api/library/tree?path=" '"children"'
check "/api/library/files?path=" '"items"'
check "/api/library/upload-scope" '"include"'
check "/api/settings" '"syno_watch"'
check "/api/settings" '"include_video"'
check "/api/settings" '"album_mode"'
check "/api/account" '"logged_in"'
check "/api/sidebar" '"version"'
check "/api/logs" '\]'
check "/api/synofoto/status" '"configured"'
check "/api/auth/status" '"password_set"'
check "/api/auth/status" '"logged_in"'
check "/api/settings" '"env"'
checkpost "/api/pipeline/sync" '{}' '"started"'
checkpost "/api/index/refresh" '{"kind":"manual"}' '"accepted"'
checkpost "/api/gphotos/sync" '{}' '"accepted"'

if [ "$fail" = 0 ]; then echo "ALL FRONTEND CONTRACTS OK"; else echo "FRONTEND CONTRACT FAILURES"; fi
exit $fail

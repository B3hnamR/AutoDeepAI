#!/usr/bin/env bash
# Start the gateway (state copy) -> create a throwaway key -> run the load test ->
# stop the gateway. One run = one binary / one set of parameters.
#
# Usage: CONC=28 TOTAL=56 ./scripts/ab-arm.sh ./bin/autodeepai
# Note: kept in sync with the same snippet in docs/performance.md §14.5 - change both.
set -euo pipefail
BIN=${1:?Usage: ab-arm.sh <binary>}
WORK=$(mktemp -d)
cp autodeepai-data.json "$WORK/state.json"    # copy: the real account pool is left alone
"$BIN" -data "$WORK/state.json" -port 10087 >"$WORK/gw.log" 2>&1 &
GW=$!
trap 'kill $GW 2>/dev/null || true; rm -rf "$WORK"' EXIT
until curl -sf -m1 -o /dev/null http://127.0.0.1:10087/healthz; do sleep 0.5; done
KEY=$(curl -sS -X POST -H 'Content-Type: application/json' -d '{"name":"ab","group":""}' \
  http://127.0.0.1:10087/admin/api/keys | sed -n 's/.*"key":"\([^"]*\)".*/\1/p')
# To test max_retries alone, drop this line in here (no rebuild needed):
# curl -sS -X POST -H 'Content-Type: application/json' -d '{"max_retries":16}' \
#   http://127.0.0.1:10087/admin/api/settings >/dev/null
BASE=http://127.0.0.1:10087 KEY="$KEY" CONC=${CONC:-28} TOTAL=${TOTAL:-56} node scripts/bench/ab-load.mjs

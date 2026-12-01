#!/usr/bin/env bash
# Per-package minimum coverage gate.
#
# Why it is needed: when the structural cleanup moves code into a new package, the tests
# tend to stay where they were. After PR-4 extracted internal/poolsvc (all the concurrency
# primitives of the account pool), its in-package coverage briefly sat at just 8.8% while
# go test ./... stayed green all the same - a coverage gate is the only automated check
# that catches this "code moved away, tests left behind" failure.
#
# The thresholds cover every core business and concurrency package, leaving ~10-15% of
# reasonable slack so small changes do not trigger false alarms, while still catching the
# regression immediately, whether tests were left behind or deleted wholesale.
#
# Usage: scripts/coverage-gate.sh   (in CI, run after go test)
set -euo pipefail

# package -> minimum coverage (integer percentage)
declare -A MIN=(
  [autodeepai/internal/upstream/deepai]=75
  [autodeepai/internal/protocol/gateway]=80
  [autodeepai/internal/security/guard]=75
  [autodeepai/internal/platform/httpx]=75
  [autodeepai/internal/platform/logx]=80
  [autodeepai/internal/core/pool]=80
  [autodeepai/internal/core/poolsvc]=70
  [autodeepai/internal/upstream/proxy]=70
  [autodeepai/internal/core/registry]=80
  [autodeepai/internal/protocol/respstate]=70
  [autodeepai/internal/server]=68
  [autodeepai/internal/core/store]=70
)

set +e
out=$(go test -count=1 -cover ./internal/... 2>&1)
test_rc=$?
set -e
printf '%s\n' "$out" | grep -E '^(ok|FAIL|---)' || true
if [ "$test_rc" -ne 0 ]; then
  echo "::error::coverage gate: go test failed (exit $test_rc)"
  exit "$test_rc"
fi

fail=0
while IFS= read -r pkg; do
  pct=$(printf '%s\n' "$out" | awk -v p="$pkg" '
    $1=="ok" && $2==p {
      for (i = 1; i <= NF; i++) {
        if ($i == "coverage:") { gsub("%", "", $(i+1)); print $(i+1); exit }
      }
    }')
  if [ -z "${pct:-}" ]; then
    echo "::error::coverage gate: no coverage read for $pkg (package failed to build or has no tests)"
    fail=1
    continue
  fi
  want=${MIN[$pkg]}
  if awk -v got="$pct" -v want="$want" 'BEGIN { exit !(got + 0 < want + 0) }'; then
    echo "::error::coverage gate: $pkg = ${pct}% < ${want}%"
    fail=1
  else
    echo "Coverage gate passed: $pkg = ${pct}% (threshold ${want}%)"
  fi
done < <(printf '%s\n' "${!MIN[@]}" | sort)

exit "$fail"

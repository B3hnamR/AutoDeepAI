#!/bin/sh
# The same checks CI runs: formatting + vet + architecture boundaries + frontend syntax
# and smoke test + (optionally) the tests.
# With --no-test only the static checks and the frontend smoke test run: CI reuses this and
# runs the tests separately under -race.
set -eu

cd "$(dirname "$0")/../.."

run_tests=1
if [ "${1:-}" = "--no-test" ]; then
	run_tests=0
fi

files=$(gofmt -l . || true)
if [ -n "$files" ]; then
	echo "These files are not formatted:"
	echo "$files"
	echo "Run make fmt to fix them."
	exit 1
fi

go vet ./...

# Architecture boundary gate (docs/server-split-plan.md §5):
# packages outside internal/server must not depend back on internal/server.
bad_deps=$(go list -f '{{.ImportPath}} {{.Imports}}' ./internal/... \
	| grep -v '^autodeepai/internal/server' \
	| grep 'autodeepai/internal/server' || true)
if [ -n "$bad_deps" ]; then
	echo "Reverse-dependency violation (packages outside server must not import internal/server):"
	echo "$bad_deps"
	exit 1
fi

# The frontend is build-free ES modules: no bundler validates the syntax for us, so each
# file is run through node's module parser here. `--input-type=module` is mandatory: without
# it node --check parses as CJS and lets ESM-only mistakes such as a top-level return through.
#
# Skipped when node is not installed (so a Go-only toolchain is not blocked); CI's
# ubuntu-latest comes with node.
if command -v node >/dev/null 2>&1; then
	for f in internal/server/web/js/*.js internal/server/web/js/render/*.js; do
		if ! node --input-type=module --check <"$f"; then
			echo "JS syntax error: $f"
			exit 1
		fi
	done
	node scripts/ci/console-smoke.mjs >/dev/null
	echo "Frontend syntax and smoke test: passed"
else
	echo "node is not installed, skipping the frontend checks"
fi

if [ "$run_tests" -eq 1 ]; then
	go test -count=1 ./...
fi

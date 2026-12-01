#!/bin/sh
# Make `go test -race` usable on Windows + scoop mingw.
#
# Background: the mingw *runtime* release packages (16.1.0-rt_v14-rev1, for example) ship
# ld.bfd.exe but no ld.exe, and the race detector has to link through cgo, so collect2
# goes looking for `ld` and reports "cannot find 'ld'".
#
# Fix: drop an ld.exe next to gcc (a copy of ld.bfd.exe). ld.bfd from binutils is a
# complete linker in its own right, and behaves identically once renamed.
#
# Usage:
#   sh scripts/race-shim.sh          # create it (skipped when already present)
#   sh scripts/race-shim.sh --check  # check only, exit non-zero when missing
#
# A scoop mingw update can drop it again; just run this once more.
set -eu

case "$(uname -s)" in
MINGW* | MSYS* | CYGWIN*) ;;
*)
	echo "Not a Windows environment, nothing to do."
	exit 0
	;;
esac

cc=$(command -v gcc || true)
if [ -z "$cc" ]; then
	echo "gcc not found: install a working C toolchain first (go test -race needs cgo)." >&2
	exit 1
fi

dir=$(dirname "$cc")

if [ -f "$dir/ld.exe" ]; then
	echo "Already in place: $dir/ld.exe"
	exit 0
fi

if [ "${1:-}" = "--check" ]; then
	echo "ld.exe is missing ($dir): go test -race will fail to link." >&2
	echo "Run sh scripts/race-shim.sh to fix it." >&2
	exit 1
fi

if [ ! -f "$dir/ld.bfd.exe" ]; then
	echo "Neither ld.exe nor ld.bfd.exe in $dir." >&2
	echo "Install a complete binutils, or switch to an MSVC / WSL toolchain that supports race." >&2
	exit 1
fi

cp "$dir/ld.bfd.exe" "$dir/ld.exe"
echo "Created $dir/ld.exe (a copy of ld.bfd.exe)"
"$dir/ld.exe" --version | head -1

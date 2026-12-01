#!/bin/sh
# Package a release: cross-compile the binaries for each platform and, when asked, create
# the GitHub Release.
#
# Usage:
#   sh scripts/release.sh                 # use git describe as the version, build only
#   sh scripts/release.sh v0.1.1          # explicit version
#   sh scripts/release.sh v0.1.1 --publish  # after building, create / update the Release with gh
#
# Output lands in dist/ (already gitignored). CGO is switched off, so every binary is a
# static single file.
set -eu

cd "$(dirname "$0")/../.."

VER=${1:-$(git describe --tags --always 2>/dev/null || echo dev)}
PUBLISH=0
if [ "${2:-}" = "--publish" ]; then
	PUBLISH=1
fi

case "$VER" in
v*) ;;
*) VER="v$VER" ;;
esac

# Version numbering rule: always vX.X.X (three numeric parts), and the release **title is
# the version itself**, with no descriptive suffix - the description belongs in the release
# notes (dist/release-notes-<ver>.md) and in docs/changes.md. Titles such as
# "v0.1.17 - fix ... proxy allocation" have appeared before: they left the release list
# ragged and unparseable by machine.
if ! printf '%s' "$VER" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
	echo "Version must be vX.X.X (e.g. v0.1.23), got: $VER" >&2
	exit 1
fi

echo "Version: $VER"
mkdir -p dist

# gh release upload takes `dist/*`: unless the previous build's output is removed, old
# version binaries are uploaded along with it (v0.1.3 hit exactly that). Clean only this
# project's own output and leave the other files in dist/ alone.
rm -f dist/autodeepai_* dist/checksums.txt

# os/arch combinations: the five most common ones for desktops and servers.
for target in \
	linux/amd64 \
	linux/arm64 \
	windows/amd64 \
	darwin/amd64 \
	darwin/arm64
do
	os=${target%/*}
	arch=${target#*/}
	out="dist/autodeepai_${VER}_${os}_${arch}"
	[ "$os" = "windows" ] && out="$out.exe"
	echo "  Building $os/$arch -> $out"
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch \
		go build -trimpath -ldflags "-s -w -X main.version=$VER" -o "$out" ./cmd/autodeepai
done

# Checksums are included so users can verify what they downloaded.
(
	cd dist
	sha256sum ./*autodeepai_* >checksums.txt 2>/dev/null ||
		shasum -a 256 ./*autodeepai_* >checksums.txt
)
echo "Wrote dist/checksums.txt"

if [ "$PUBLISH" -eq 1 ]; then
	if ! command -v gh >/dev/null 2>&1; then
		echo "gh is not installed, skipping publication (the binaries are in dist/)"
		exit 1
	fi
	NOTES="dist/release-notes-$VER.md"
	[ -f "$NOTES" ] || NOTES=""
	# Upload only this version's assets: dist/ still holds release notes from earlier versions
	# (gitignored, they pile up over time), and `dist/*` would attach them all to every Release
	# (before v0.1.26 each Release carried a dozen or so stale notes). Take only this version's
	# binaries + checksums + this version's notes.
	ASSETS=""
	for f in dist/autodeepai_${VER}_* dist/checksums.txt; do
		[ -e "$f" ] && ASSETS="$ASSETS $f"
	done
	[ -n "$NOTES" ] && ASSETS="$ASSETS $NOTES"
	if gh release view "$VER" >/dev/null 2>&1; then
		echo "Release $VER already exists: overwrite its assets and normalise the title"
		gh release upload "$VER" $ASSETS --clobber
		gh release edit "$VER" --title "$VER"
		if [ -n "$NOTES" ]; then
			gh release edit "$VER" --notes-file "$NOTES"
		fi
	elif [ -n "$NOTES" ]; then
		gh release create "$VER" $ASSETS --title "$VER" --notes-file "$NOTES"
	else
		gh release create "$VER" $ASSETS \
			--title "$VER" \
			--notes "AutoDeepAI $VER (details in docs/changes.md)"
	fi
	echo "Published: $(gh release view "$VER" --json url -q .url)"
fi

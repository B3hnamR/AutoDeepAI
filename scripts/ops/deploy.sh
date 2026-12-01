#!/bin/sh
# Deploy / roll back: build -> stamp an immutable tag -> start the container -> wait for
# the health check -> print a summary.
#
# Usage:
#   sh scripts/deploy.sh                  # build and deploy at whatever git describe reports
#   sh scripts/deploy.sh v0.1.13          # explicit version
#   AUTODEEP_IMAGE=autodeepai:local-20261122-v0.1.12-abc1234 sh scripts/deploy.sh
#                                          # no build, roll straight back to an old image
#
# Conventions:
#   - image tags look like `<repo>:local-<date>-<version>-<short sha>`: immutable, and they
#     trace back to a commit;
#   - secrets go in `AUTODEEP_ENV_FILE` (default /etc/autodeepai.env, 0600); `.env` holds
#     only the deployment parameters compose interpolates (VERSION / IMAGE / ADDR);
#   - the health check reads the container's own healthcheck status (wget /healthz inside the
#     image); on failure it prints the recent logs and **leaves the old container** in place
#     for comparison, and emits the rollback command once compose has replaced it.
set -eu

cd "$(dirname "$0")/../.."

TAG=${1:-$(git describe --tags --always 2>/dev/null || echo dev)}

# Version consistency: a tag passed on the command line has to equal the current HEAD.
# This bit us on 2026-11-22: `git fetch --tags` failed with a TLS error on the server, so
# the tag never landed, yet the script went on building and produced an image mislabelled
# `local-<date>-v0.1.15-<previous sha>`.
if [ -n "${1:-}" ] && git rev-parse --git-dir >/dev/null 2>&1; then
	if ! git rev-parse -q --verify "refs/tags/$1" >/dev/null; then
		echo "!! tag $1 is not present locally (run git fetch --tags first, or double-check the version number)" >&2
		exit 1
	fi
	if [ "$(git rev-parse "$1^{commit}")" != "$(git rev-parse HEAD)" ]; then
		echo "!! HEAD ($(git rev-parse --short HEAD)) does not match $1, refusing to label the wrong version of the code" >&2
		exit 1
	fi
fi
SHA=$(git rev-parse --short HEAD 2>/dev/null || echo nogit)
STAMP=$(date +%Y%m%d)
IMAGE=${AUTODEEP_IMAGE:-autodeepai:local-${STAMP}-${TAG}-${SHA}}
WAIT=${DEPLOY_WAIT:-90}
ENV_FILE=${AUTODEEP_ENV_FILE:-/etc/autodeepai.env}

if [ ! -f "$ENV_FILE" ]; then
	echo "$ENV_FILE is missing: the secrets (accounts / passwords / proxies / machine fingerprint) belong here." >&2
	echo "Use .env.example as the template; chmod 600 and owned by root is recommended." >&2
	exit 1
fi

PREV=$(docker inspect autodeepai --format '{{.Config.Image}}' 2>/dev/null || true)

echo "== Building $IMAGE (VERSION=$TAG, env_file=$ENV_FILE)"
AUTODEEP_IMAGE=$IMAGE VERSION=$TAG docker compose build --build-arg VERSION="$TAG"

echo "== Starting (this will not trigger a second build)"
AUTODEEP_IMAGE=$IMAGE VERSION=$TAG docker compose up -d --no-build

echo "== Waiting for the health check (up to ${WAIT}s)"
i=0
state=unknown
while [ "$i" -lt "$WAIT" ]; do
	state=$(docker inspect autodeepai --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}nohealth{{end}}' 2>/dev/null || echo missing)
	case "$state" in
	healthy) break ;;
	nohealth)
		# Fallback for older images that have no healthcheck: ask /healthz directly.
		if docker exec autodeepai wget -q -O - http://127.0.0.1:10087/healthz >/dev/null 2>&1; then
			state=healthy
			break
		fi
		;;
	esac
	i=$((i + 2))
	sleep 2
done

if [ "$state" != "healthy" ]; then
	echo "!! Health check did not pass (state=$state, waited ${i}s)" >&2
	echo "--- Last 40 log lines ---" >&2
	docker logs --tail 40 autodeepai >&2 2>&1 || true
	if [ -n "${PREV:-}" ] && [ "$PREV" != "$IMAGE" ]; then
		echo "--- Rollback command ---" >&2
		echo "AUTODEEP_IMAGE=$PREV docker compose up -d --no-build" >&2
	fi
	exit 1
fi

echo "== Health check passed"
docker exec autodeepai wget -q -O - http://127.0.0.1:10087/healthz 2>/dev/null | head -c 600 || true
echo
echo "Image: $IMAGE"
[ -n "${PREV:-}" ] && echo "Previous: $PREV (rollback: AUTODEEP_IMAGE=$PREV docker compose up -d --no-build)"

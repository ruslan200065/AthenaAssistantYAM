#!/bin/sh
# Build the static aarch64 station daemon.
#
#   ./build.sh    # -> dist/athena
set -eu
root=$(CDPATH='' cd "$(dirname "$0")" && pwd)
cd "$root"
mkdir -p dist
tmp=$(mktemp -d "dist/.athena-build.XXXXXX")
trap 'rm -f "$tmp/athena"; rmdir "$tmp"' 0
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o "$tmp/athena" ./cmd/athena
mv -f "$tmp/athena" dist/athena
echo "built dist/athena"

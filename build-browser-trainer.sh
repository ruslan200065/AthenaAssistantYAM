#!/bin/sh
# Build the browser-hosted Go trainer and matching runtime glue.
set -eu
root=$(CDPATH='' cd "$(dirname "$0")" && pwd)
cd "$root"
mkdir -p dist
tmp=$(mktemp -d "dist/.wake-trainer.XXXXXX")
trap 'rm -f "$tmp/trainer.wasm" "$tmp/trainer.wasm.gz" "$tmp/wasm_exec.js"; rmdir "$tmp"' 0
CGO_ENABLED=0 GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o "$tmp/trainer.wasm" ./cmd/wake-trainer
gzip -n -9 < "$tmp/trainer.wasm" > "$tmp/trainer.wasm.gz"
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" "$tmp/wasm_exec.js"
mv -f "$tmp/trainer.wasm.gz" "$tmp/wasm_exec.js" dist/

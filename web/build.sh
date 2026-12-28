#!/bin/sh
# Builds the engine for the browser. Serve this folder with any static server.
cd "$(dirname "$0")/.." || exit 1
cp "$(go env GOROOT)/lib/wasm/wasm_exec.js" web/
GOOS=js GOARCH=wasm go build -trimpath -ldflags="-s -w" -o web/minusone.wasm ./web/lab

#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
command -v go >/dev/null || { echo "Install Go and add it to PATH." >&2; exit 1; }
export GOMAXPROCS=${GOMAXPROCS:-4}
cd "$ROOT"
case "${1:-build}" in
 build) mkdir -p bin; go build -trimpath -o bin/webcode ./cmd/webcode ;;
 test) go test -p 2 -count=1 -timeout 240s ./... ;;
 race) RN_NEXT_RUNNER_RACE=1 go test -p 2 -race -count=1 -timeout 300s ./... ;;
 vet) go vet ./... ;;
 selftest) test -x bin/webcode; OUT="$(mktemp -d)/selftest"; bin/webcode selftest --out "$OUT" ;;
 *) echo "Usage: $0 build|test|race|vet |selftest" >&2; exit 2 ;;
esac

#!/bin/sh
# Stop only the identified webcode development frontend. Detached jobs are not cancelled.
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
STATE=${RN_NEXT_STATE:-"$ROOT/.webcode/dev-node"}
BIN="$ROOT/bin/webcode"
if [ ! -f "$STATE/frontend.pid" ]; then echo "No webcode development PID file."; exit 0; fi
PID=$(cat "$STATE/frontend.pid")
case "$PID" in ''|0|1|*[!0-9]*) echo "Invalid development PID file." >&2; exit 1;; esac
if ! kill -0 "$PID" 2>/dev/null; then echo "webcode frontend is not running."; exit 0; fi
ACTUAL=$(tr '\000' '\n' < "/proc/$PID/cmdline" | head -n 1)
MATCH=$(tr '\000' '\n' < "/proc/$PID/cmdline" | grep -Fxc -- "$STATE" || true)
if [ "$ACTUAL" != "$BIN" ] || [ "$MATCH" != 1 ]; then echo "PID identity/state mismatch; refusing to signal an unrelated process." >&2; exit 1; fi
kill -TERM "$PID"
i=0
while kill -0 "$PID" 2>/dev/null && [ "$i" -lt 40 ]; do i=$((i+1)); sleep 0.2; done
if kill -0 "$PID" 2>/dev/null; then echo "Frontend has not stopped; inspect before further action." >&2; exit 1; fi
rm -f -- "$STATE/frontend.pid"
echo "webcode frontend stopped. Existing job runners keep their own lifetimes."

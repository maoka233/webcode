#!/bin/sh
# Linux development launcher. It does not install a system service.
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
STATE=${RN_NEXT_STATE:-"$ROOT/.webcode/dev-node"}
BIN="$ROOT/bin/webcode"
umask 077
mkdir -p "$STATE"
if [ ! -x "$BIN" ]; then echo "Build bin/webcode first." >&2; exit 1; fi
if [ -f "$STATE/frontend.pid" ]; then
  PID=$(cat "$STATE/frontend.pid")
  case "$PID" in ''|*[!0-9]*) echo "Invalid development PID file." >&2; exit 1;; esac
  if kill -0 "$PID" 2>/dev/null; then
    ACTUAL=$(tr '\000' '\n' < "/proc/$PID/cmdline" | head -n 1)
    if [ "$ACTUAL" = "$BIN" ]; then echo "webcode is already running with PID $PID"; exit 0; fi
    echo "PID file belongs to another process; inspect before starting." >&2; exit 1
  fi
fi
nohup setsid "$BIN" serve --state "$STATE" --node dev-node --root "${WEBCODE_WORKSPACE_ROOT:-$ROOT}" --listen 127.0.0.1:7331 </dev/null >>"$STATE/frontend.log" 2>&1 &
PID=$!
printf '%s\n' "$PID" > "$STATE/frontend.pid"
i=0
while [ "$i" -lt 30 ]; do
  if ! kill -0 "$PID" 2>/dev/null; then echo "webcode exited; inspect $STATE/frontend.log" >&2; exit 1; fi
  if curl --max-time 1 -fsS http://127.0.0.1:7331/healthz; then printf '\nPID %s\n' "$PID"; exit 0; fi
  i=$((i+1)); sleep 0.2
done
echo "Health check did not become ready; inspect $STATE/frontend.log" >&2
exit 1

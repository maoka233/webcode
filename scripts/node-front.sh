#!/bin/sh
# Explicit per-node development lifecycle; no SSH at execution time, no service
# manager registration. Only the exact recorded frontend is ever signalled.
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
BIN="$ROOT/current/webcode"
STATE="$ROOT/state"
CONFIG="$ROOT/node.json"
PIDFILE="$ROOT/frontend.pid"
LOCK="$ROOT/private/frontend.lock"
umask 077
if [ ! -d "$ROOT/private" ] || [ ! -f "$ROOT/listen.address" ]; then
  echo "Install beside current/, private/, node.json and listen.address." >&2; exit 1
fi
ADDRESS=$(cat "$ROOT/listen.address")
case "$ADDRESS" in ''|*[!0-9.:]*) echo "Expected an explicit numeric IPv4:port." >&2; exit 1;; esac
if ! mkdir "$LOCK" 2>/dev/null; then echo "Lifecycle action already active; inspect stale locks manually." >&2; exit 1; fi
trap 'rmdir "$LOCK"' EXIT
trap 'exit 1' HUP INT TERM
PID=""
if [ -f "$PIDFILE" ]; then
  PID=$(cat "$PIDFILE")
  case "$PID" in ''|0|1|*[!0-9]*) echo "Invalid PID file." >&2; exit 1;; esac
fi
live() {
  [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null && ! ps -p "$PID" -o stat= 2>/dev/null | grep -q '^Z'
}
owned() {
  ACTUAL=$(ps -ww -p "$PID" -o command=)
  EXPECTED="$BIN serve --state $STATE --listen $ADDRESS --config $CONFIG"
  [ "$ACTUAL" = "$EXPECTED" ]
}
case "${1:-status}" in
 start)
  if live; then
    if owned; then echo "Existing node frontend PID $PID; readiness requires authenticated MCP check."; exit 0; fi
    echo "PID belongs to a different command; refusing to proceed." >&2; exit 1
  fi
  [ -x "$BIN" ] && [ -f "$CONFIG" ] || { echo "Missing node binary or configuration." >&2; exit 1; }
  GOMAXPROCS=${GOMAXPROCS:-2} GOMEMLIMIT=${GOMEMLIMIT:-64MiB} \
    nohup "$BIN" serve --state "$STATE" --listen "$ADDRESS" --config "$CONFIG" \
    </dev/null >>"$ROOT/frontend.log" 2>&1 &
  PID=$!
  printf '%s\n' "$PID" > "$PIDFILE"
  sleep 1
  if ! live || ! owned; then echo "Frontend did not remain running; inspect $ROOT/frontend.log" >&2; exit 1; fi
  echo "Started node frontend PID $PID; verify readiness via authenticated MCP."
  ;;
 stop)
  if ! live; then echo "Recorded frontend is not running."; exit 0; fi
  owned || { echo "PID identity mismatch; refusing to signal unrelated process." >&2; exit 1; }
  kill -TERM "$PID"
  i=0
  while live && [ "$i" -lt 10 ]; do sleep 1; i=$((i+1)); done
  if live; then echo "Frontend has not stopped; inspect instead of force-killing." >&2; exit 1; fi
  rm -f "$PIDFILE"
  echo "Node frontend stopped; independently running jobs were not cancelled."
  ;;
 status)
  if live && owned; then echo "Node frontend PID $PID is running; health not asserted."; else echo "No matching running frontend."; exit 1; fi
  ;;
 *) echo "Usage: $0 start|stop|status" >&2; exit 1;;
esac

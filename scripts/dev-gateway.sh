#!/bin/sh
# Linux development only. No public tunnel or operating-system service.
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
STATE="$ROOT/.webcode/gateway"
CONFIG=${RN_NEXT_GATEWAY_CONFIG:-"$STATE/config.json"}
BIN="$ROOT/bin/webcode"
ADDRESS=127.0.0.1:7332
PIDFILE="$STATE/frontend.pid"
umask 077
mkdir -p "$STATE"
case "$CONFIG" in /*) ;; *) echo "Gateway configuration must be an absolute path." >&2; exit 1;; esac
if ! mkdir "$STATE/lifecycle.lock" 2>/dev/null; then echo "Another gateway lifecycle action is active; inspect before removing its lock." >&2; exit 1; fi
trap 'rmdir "$STATE/lifecycle.lock"' EXIT
trap 'exit 1' HUP INT TERM
PID=""
if [ -f "$PIDFILE" ]; then
  PID=$(cat "$PIDFILE")
  case "$PID" in ''|0|1|*[!0-9]*) echo "Invalid gateway PID file." >&2; exit 1;; esac
fi
live() {
  [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null && ! grep -q '^State:.*Z' "/proc/$PID/status" 2>/dev/null
}
owned() {
  ACTUAL=$(tr '\000' '\n' < "/proc/$PID/cmdline" | head -n 1)
  MODE=$(tr '\000' '\n' < "/proc/$PID/cmdline" | sed -n '2p')
  MATCH=$(tr '\000' '\n' < "/proc/$PID/cmdline" | grep -Fxc -- "$CONFIG" || true)
  [ "$ACTUAL" = "$BIN" ] && [ "$MODE" = gateway ] && [ "$MATCH" = 1 ]
}
case "${1:-status}" in
  start)
    if live; then
      if owned; then echo "webcode gateway already running, PID $PID"; exit 0; fi
      echo "PID belongs to another process; no action taken." >&2; exit 1
    fi
    [ -x "$BIN" ] || { echo "Build bin/webcode first." >&2; exit 1; }
    [ -f "$CONFIG" ] || { echo "Create $CONFIG with explicit node/instance pins; see docs/gateway.md." >&2; exit 1; }
    nohup setsid "$BIN" gateway --config "$CONFIG" --listen "$ADDRESS" </dev/null >>"$STATE/frontend.log" 2>&1 &
    PID=$!
    printf '%s\n' "$PID" > "$PIDFILE"
    i=0
    while [ "$i" -lt 40 ]; do
      if ! live; then echo "Gateway exited; inspect $STATE/frontend.log" >&2; exit 1; fi
      HEALTH=$(curl --max-time 1 -fsS "http://$ADDRESS/healthz" 2>/dev/null || true)
      if printf '%s' "$HEALTH" | grep -q '"gateway":true'; then printf '%s\nPID %s\n' "$HEALTH" "$PID"; exit 0; fi
      i=$((i+1)); sleep 0.2
    done
    echo "Gateway did not become ready; inspect $STATE/frontend.log" >&2; exit 1
    ;;
  stop)
    if ! live; then echo "Gateway is not running."; exit 0; fi
    owned || { echo "PID identity/config mismatch; no signal sent." >&2; exit 1; }
    kill -TERM "$PID"
    i=0
    while live && [ "$i" -lt 40 ]; do i=$((i+1)); sleep 0.2; done
    if live; then echo "Gateway has not stopped; inspect before further action." >&2; exit 1; fi
    rm -f -- "$PIDFILE"
    echo "Gateway stopped. Node-owned jobs were not cancelled."
    ;;
  status)
    if live && owned; then curl --max-time 2 -fsS "http://$ADDRESS/healthz"; printf '\nPID %s\n' "$PID"; else echo "Gateway is not running."; fi
    ;;
  *) echo "Usage: $0 start|stop|status" >&2; exit 1;;
esac

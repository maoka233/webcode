#!/bin/sh
# Construct and inspect native events; do not post input or request permissions.
set -eu
[ "$(uname -s)" = Darwin ] || { echo 'Native macOS required.' >&2; exit 1; }
ROOT=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
TMP=$(mktemp -d "${TMPDIR:-/tmp}/webcode-event-tests.XXXXXX")
trap 'rm -rf "$TMP"' EXIT HUP INT TERM
xcrun swiftc -swift-version 5 -parse-as-library -O -framework CoreGraphics \
 "$ROOT/native/macos/InputEvents.swift" "$ROOT/native/macos/InputEventsTests.swift" \
 -o "$TMP/event-tests"
"$TMP/event-tests"

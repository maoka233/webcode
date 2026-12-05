#!/bin/sh
# Build a NEW helper bundle; never modify running services or TCC permissions.
set -eu
[ "$(uname -s)" = Darwin ] || { echo 'Build this helper on macOS with the Apple SDK.' >&2; exit 1; }
ROOT=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
OUT=${1:-"$ROOT/bin/WebcodeComputer.app"}
[ ! -e "$OUT" ] || { echo 'Refusing to overwrite an existing app bundle; use a new release directory.' >&2; exit 1; }
SDK=$(xcrun --sdk macosx --show-sdk-path)
ARCH=$(uname -m)
case "$ARCH" in arm64|x86_64) ;; *) echo 'Unsupported build architecture.' >&2; exit 1;; esac
mkdir -p "$OUT/Contents/MacOS"
cat > "$OUT/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>dev.webcode.computer-helper</string>
<key>CFBundleName</key><string>Webcode Computer</string>
<key>CFBundleExecutable</key><string>webcode-computer-helper</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleVersion</key><string>0.1.0</string>
<key>LSMinimumSystemVersion</key><string>14.0</string>
<key>LSUIElement</key><true/>
<key>NSHighResolutionCapable</key><true/>
</dict></plist>
PLIST
xcrun swiftc -swift-version 5 -parse-as-library -O -sdk "$SDK" \
 -target "$ARCH-apple-macosx14.0" -framework AppKit -framework ScreenCaptureKit \
 -framework ApplicationServices -framework CoreGraphics \
 "$ROOT/native/macos/InputEvents.swift" "$ROOT/native/macos/StationaryHold.swift" "$ROOT/native/macos/ComputerHelper.swift" \
 -o "$OUT/Contents/MacOS/webcode-computer-helper"
# Ad-hoc signing is only for local builds, not a stable deployment identity.
IDENTITY=${WEBCODE_SIGN_IDENTITY:--}
codesign --sign "$IDENTITY" --identifier dev.webcode.computer-helper --timestamp=none "$OUT"
codesign --verify --strict "$OUT"
printf 'Built only (not installed): %s\n' "$OUT"

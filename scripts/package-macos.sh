#!/usr/bin/env bash
# Build a self-contained macOS .app bundle for inote (desktop app) and copy
# the Go server binary next to it. Output: dist/inote.app and dist/inote-server.
#
# Usage: scripts/package-macos.sh
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export PATH="$HOME/.cargo/bin:$PATH"

DIST="$REPO_ROOT/dist"
APP="$DIST/inote.app"
VERSION="$(sed -n 's/^version = "\(.*\)"/\1/p' "$REPO_ROOT/desktop/Cargo.toml" | head -1)"
VERSION="${VERSION:-0.1.0}"

echo "[package] building release binaries (version $VERSION)"
(cd "$REPO_ROOT/desktop" && cargo build --release -p inote-app)
(cd "$REPO_ROOT/server" && go build -trimpath -ldflags "-s -w" -o "$DIST/inote-server" ./cmd/inote-server)

echo "[package] assembling $APP"
rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
cp "$REPO_ROOT/desktop/target/release/inote-app" "$APP/Contents/MacOS/inote-app"

cat > "$APP/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleName</key><string>inote</string>
  <key>CFBundleDisplayName</key><string>inote</string>
  <key>CFBundleIdentifier</key><string>app.inote.desktop</string>
  <key>CFBundleVersion</key><string>$VERSION</string>
  <key>CFBundleShortVersionString</key><string>$VERSION</string>
  <key>CFBundleExecutable</key><string>inote-app</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleInfoDictionaryVersion</key><string>6.0</string>
  <key>LSMinimumSystemVersion</key><string>12.0</string>
  <key>NSHighResolutionCapable</key><true/>
  <key>NSPrincipalClass</key><string>NSApplication</string>
</dict>
</plist>
PLIST

# Ad-hoc sign so Gatekeeper allows local launch of the unsigned build.
codesign --force --deep --sign - "$APP" >/dev/null 2>&1 || true

echo "[package] done:"
echo "  $APP"
echo "  $DIST/inote-server"

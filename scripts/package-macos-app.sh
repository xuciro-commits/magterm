#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

APP_NAME="Magterm"
BUNDLE_ID="dev.magterm.app"
BIN_PATH="$ROOT_DIR/bin/magterm"
STAGE_APP="$ROOT_DIR/bin/${APP_NAME}.app"
DEST_APP="${MAGTERM_APP_PATH:-/Applications/${APP_NAME}.app}"

mkdir -p "$ROOT_DIR/bin"
TMP_BIN="$ROOT_DIR/bin/.magterm.build.$$"
CGO_ENABLED=0 go build -tags nethttpomithttp2 -trimpath -ldflags="-s -w" -o "$TMP_BIN" ./cmd/magterm
chmod 0755 "$TMP_BIN"

VERSION="$("$TMP_BIN" --version 2>/dev/null || echo "0.8.4")"

rm -rf "$STAGE_APP"
mkdir -p "$STAGE_APP/Contents/MacOS" "$STAGE_APP/Contents/Resources"
cp "$TMP_BIN" "$STAGE_APP/Contents/MacOS/magterm"
chmod 0755 "$STAGE_APP/Contents/MacOS/magterm"

# One vector source for the web mark, native template tray and application icon.
ICON_SOURCE="$ROOT_DIR/internal/gateway/web/favicon.svg"
ICON_DIR="$(mktemp -d)"
trap 'rm -rf "$ICON_DIR"' EXIT
mkdir -p "$ICON_DIR/AppIcon.iconset"
swift "$ROOT_DIR/scripts/render-macos-icon.swift" "$ICON_SOURCE" "$ICON_DIR"
iconutil -c icns "$ICON_DIR/AppIcon.iconset" -o "$STAGE_APP/Contents/Resources/AppIcon.icns"
cp "$ICON_DIR/TrayBird.png" "$STAGE_APP/Contents/Resources/TrayBird.png"

cat > "$STAGE_APP/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>zh_CN</string>
  <key>CFBundleDisplayName</key>
  <string>${APP_NAME}</string>
  <key>CFBundleExecutable</key>
  <string>magterm</string>
  <key>CFBundleIconFile</key>
  <string>AppIcon</string>
  <key>CFBundleIdentifier</key>
  <string>${BUNDLE_ID}</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>${APP_NAME}</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>${VERSION}</string>
  <key>CFBundleVersion</key>
  <string>${VERSION}</string>
  <key>LSMinimumSystemVersion</key>
  <string>13.0</string>
  <key>LSUIElement</key>
  <true/>
  <key>NSAppleEventsUsageDescription</key>
  <string>Magterm 需要自动化权限以执行原生 AppleScript 与桌面控制命令。</string>
  <key>NSScreenCaptureUsageDescription</key>
  <string>Magterm 需要屏幕录制权限以支持原生屏幕与窗口截图。</string>
  <key>NSDesktopFolderUsageDescription</key>
  <string>Magterm 需要访问桌面目录以执行本地终端任务。</string>
  <key>NSDocumentsFolderUsageDescription</key>
  <string>Magterm 需要访问文稿目录以执行本地终端任务。</string>
  <key>NSDownloadsFolderUsageDescription</key>
  <string>Magterm 需要访问下载目录以执行本地终端任务。</string>
</dict>
</plist>
PLIST

# Discover stable Apple Developer signing identity so TCC grants survive all future rebuilds
SIGN_LINE="$(security find-identity -v -p codesigning 2>/dev/null | grep -E '"(Developer ID Application|Apple Development):' | head -n 1 || true)"
if [[ -n "$SIGN_LINE" ]]; then
  SIGN_HASH="$(echo "$SIGN_LINE" | awk '{print $2}')"
  SIGN_CN="$(echo "$SIGN_LINE" | sed -E 's/.*"([^"]+)".*/\1/')"
  TEAM_ID="$(security find-certificate -c "$SIGN_CN" -p 2>/dev/null | openssl x509 -noout -subject 2>/dev/null | sed -nE 's/.*OU *= *([A-Z0-9]+).*/\1/p' | head -n 1)"
  if [[ -n "$TEAM_ID" ]]; then
    REQ="designated => identifier \"${BUNDLE_ID}\" and anchor apple generic and certificate leaf[subject.OU] = \"${TEAM_ID}\""
    codesign --force --sign "$SIGN_HASH" -r="$REQ" "$STAGE_APP"
    codesign --force --sign "$SIGN_HASH" --identifier "$BUNDLE_ID" -r="$REQ" "$TMP_BIN"
    echo "Signed ${APP_NAME}.app with ${SIGN_CN} (Team ${TEAM_ID}, persistent TCC requirement)"
  else
    codesign --force --sign "$SIGN_HASH" "$STAGE_APP"
    codesign --force --sign "$SIGN_HASH" --identifier "$BUNDLE_ID" "$TMP_BIN"
    echo "Signed ${APP_NAME}.app with ${SIGN_CN}"
  fi
else
  codesign --force --sign - --identifier "$BUNDLE_ID" "$STAGE_APP"
  codesign --force --sign - --identifier "$BUNDLE_ID" "$TMP_BIN"
  echo "Warning: No Apple Developer identity found; signed ad-hoc (TCC may re-prompt after rebuild)"
fi

codesign --verify --deep --strict "$STAGE_APP"

if [[ -w "$(dirname "$DEST_APP")" ]]; then
  rm -rf "$DEST_APP"
  mv "$STAGE_APP" "$DEST_APP"
  /System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister -f "$DEST_APP" >/dev/null 2>&1 || true
  echo "Installed $DEST_APP"
fi

mv -f "$TMP_BIN" "$BIN_PATH"

if [[ "$DEST_APP" == "/Applications/Magterm.app" ]]; then
  mkdir -p "$HOME/.local/bin"
  CLI="$HOME/.local/bin/magterm"
  if [[ ! -e "$CLI" && ! -L "$CLI" ]]; then
    ln -s "$DEST_APP/Contents/MacOS/magterm" "$CLI"
  elif [[ "$(readlink "$CLI" 2>/dev/null || true)" != "$DEST_APP/Contents/MacOS/magterm" ]]; then
    echo "Existing CLI preserved: $CLI" >&2
  fi
fi

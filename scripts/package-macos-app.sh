#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

APP_NAME="QuickRun"
BUNDLE_ID="dev.quickrun.app"
BIN_PATH="$ROOT_DIR/bin/quickrun"
STAGE_APP="$ROOT_DIR/bin/${APP_NAME}.app"
DEST_APP="${QUICKRUN_APP_PATH:-/Applications/${APP_NAME}.app}"

mkdir -p "$ROOT_DIR/bin"
TMP_BIN="$ROOT_DIR/bin/.quickrun.build.$$"
CGO_ENABLED=0 go build -trimpath -o "$TMP_BIN" ./cmd/quickrun
chmod 0755 "$TMP_BIN"

VERSION="$("$TMP_BIN" --version 2>/dev/null || echo "0.8.0")"

rm -rf "$STAGE_APP"
mkdir -p "$STAGE_APP/Contents/MacOS" "$STAGE_APP/Contents/Resources"
cp "$TMP_BIN" "$STAGE_APP/Contents/MacOS/quickrun"
chmod 0755 "$STAGE_APP/Contents/MacOS/quickrun"

# Generate native AppIcon.icns once and cache in .build/AppIcon.icns
mkdir -p "$ROOT_DIR/.build"
ICON_CACHE="$ROOT_DIR/.build/AppIcon.icns"
if [[ ! -f "$ICON_CACHE" ]] && command -v swift >/dev/null 2>&1 && command -v iconutil >/dev/null 2>&1; then
  TMP_ICONSET="$(mktemp -d)/AppIcon.iconset"
  mkdir -p "$TMP_ICONSET"
  swift - "$TMP_ICONSET" <<'SWIFT' >/dev/null 2>&1 || true
import AppKit
let outDir = CommandLine.arguments[1]
let sizes = [16, 32, 64, 128, 256, 512, 1024]
for sz in sizes {
    let img = NSImage(size: NSSize(width: sz, height: sz))
    img.lockFocus()
    let rect = NSRect(x: Double(sz)*0.08, y: Double(sz)*0.08, width: Double(sz)*0.84, height: Double(sz)*0.84)
    let path = NSBezierPath(roundedRect: rect, xRadius: Double(sz)*0.20, yRadius: Double(sz)*0.20)
    NSColor(calibratedRed: 0.09, green: 0.10, blue: 0.13, alpha: 1.0).setFill()
    path.fill()
    let attrs: [NSAttributedString.Key: Any] = [
        .font: NSFont.monospacedSystemFont(ofSize: Double(sz)*0.40, weight: .bold),
        .foregroundColor: NSColor(calibratedRed: 0.35, green: 0.72, blue: 1.0, alpha: 1.0)
    ]
    let s = NSString(string: ">_")
    let tsize = s.size(withAttributes: attrs)
    s.draw(at: NSPoint(x: (Double(sz)-tsize.width)/2.0, y: (Double(sz)-tsize.height)/2.0), withAttributes: attrs)
    img.unlockFocus()
    if let tiff = img.tiffRepresentation, let rep = NSBitmapImageRep(data: tiff),
       let png = rep.representation(using: .png, properties: [:]) {
        if sz <= 512 {
            try? png.write(to: URL(fileURLWithPath: "\(outDir)/icon_\(sz)x\(sz).png"))
        }
        if sz >= 32 {
            let half = sz / 2
            try? png.write(to: URL(fileURLWithPath: "\(outDir)/icon_\(half)x\(half)@2x.png"))
        }
    }
}
SWIFT
  iconutil -c icns "$TMP_ICONSET" -o "$ICON_CACHE" >/dev/null 2>&1 || true
  rm -rf "$(dirname "$TMP_ICONSET")"
fi

if [[ -f "$ICON_CACHE" ]]; then
  cp "$ICON_CACHE" "$STAGE_APP/Contents/Resources/AppIcon.icns"
fi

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
  <string>quickrun</string>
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
  <string>QuickRun 需要自动化权限以执行原生 AppleScript 与桌面控制命令。</string>
  <key>NSScreenCaptureUsageDescription</key>
  <string>QuickRun 需要屏幕录制权限以支持原生屏幕与窗口截图。</string>
  <key>NSDesktopFolderUsageDescription</key>
  <string>QuickRun 需要访问桌面目录以执行本地终端任务。</string>
  <key>NSDocumentsFolderUsageDescription</key>
  <string>QuickRun 需要访问文稿目录以执行本地终端任务。</string>
  <key>NSDownloadsFolderUsageDescription</key>
  <string>QuickRun 需要访问下载目录以执行本地终端任务。</string>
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

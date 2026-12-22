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

VERSION="$("$TMP_BIN" --version)"

rm -rf "$STAGE_APP"
mkdir -p "$STAGE_APP/Contents/MacOS" "$STAGE_APP/Contents/Resources"
cp "$TMP_BIN" "$STAGE_APP/Contents/MacOS/magterm"
chmod 0755 "$STAGE_APP/Contents/MacOS/magterm"

ICON_SOURCE="$ROOT_DIR/internal/gateway/web/favicon.svg"
ICON_DIR="$(mktemp -d)"
TMP_COMMUNITY_KEYCHAIN=""
cleanup_packaging() {
  if [[ -n "$TMP_COMMUNITY_KEYCHAIN" ]]; then
    security delete-keychain "$TMP_COMMUNITY_KEYCHAIN" >/dev/null 2>&1 || true
  fi
  rm -rf "$ICON_DIR"
}
trap cleanup_packaging EXIT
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
  <key>NSAppSleepDisabled</key>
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

IDENTITIES="$(security find-identity -v -p codesigning 2>/dev/null || true)"
if [[ -n "${MAGTERM_SIGN_IDENTITY:-}" ]]; then
  SIGN_LINE="$(printf '%s\n' "$IDENTITIES" | awk -v id="$MAGTERM_SIGN_IDENTITY" '$2==id {print}')"
  if [[ -z "$SIGN_LINE" ]]; then echo "Requested signing identity is unavailable" >&2; exit 1; fi
else
  SIGN_LINE="$(printf '%s\n' "$IDENTITIES" | grep -E '"(Developer ID Application|Apple Development):' | head -n 1 || true)"
fi
SIGN_OPTIONS=()
if [[ "${MAGTERM_REQUIRE_DEVELOPER_ID:-0}" == 1 ]]; then
  if [[ -z "${MAGTERM_SIGN_IDENTITY:-}" || "$SIGN_LINE" != *'"Developer ID Application:'* ]]; then
    echo "Official distribution requires an explicit Developer ID Application identity" >&2; exit 1
  fi
  SIGN_OPTIONS=(--options runtime --timestamp)
fi
if [[ -z "${MAGTERM_COMMUNITY_KEYCHAIN:-}" && -z "${MAGTERM_SIGN_IDENTITY:-}" && "${MAGTERM_REQUIRE_DEVELOPER_ID:-0}" != 1 ]]; then
  COMMUNITY_DIR="${MAGTERM_COMMUNITY_SIGNING_DIR:-$HOME/.config/magterm-release-signing}"
  COMMUNITY_CERT="$ROOT_DIR/scripts/signing/community.pem"
  WANT_COMMUNITY=0
  if [[ "${MAGTERM_USE_COMMUNITY_SIGNING:-0}" == 1 ]]; then
    WANT_COMMUNITY=1
  elif [[ -d "$DEST_APP" ]]; then
    DEST_SIG="$(codesign -d --verbose=4 "$DEST_APP" 2>&1 || true)"
    if grep -qx 'Authority=Magterm Community Code Signing' <<< "$DEST_SIG"; then
      WANT_COMMUNITY=1
    fi
  fi
  if [[ "$WANT_COMMUNITY" == 1 && -f "$COMMUNITY_DIR/community.p12" && -f "$COMMUNITY_DIR/community.password" && -f "$COMMUNITY_CERT" ]]; then
    MAGTERM_COMMUNITY_SHA1="$(openssl x509 -in "$COMMUNITY_CERT" -noout -fingerprint -sha1 | cut -d= -f2 | tr -d :)"
    TMP_COMMUNITY_KEYCHAIN="$ICON_DIR/community.keychain-db"
    TMP_KC_PW="$(openssl rand -hex 24)"
    P12_PW="$(tr -d '\r\n' < "$COMMUNITY_DIR/community.password")"
    security create-keychain -p "$TMP_KC_PW" "$TMP_COMMUNITY_KEYCHAIN"
    security set-keychain-settings -lut 300 "$TMP_COMMUNITY_KEYCHAIN"
    security unlock-keychain -p "$TMP_KC_PW" "$TMP_COMMUNITY_KEYCHAIN"
    security import "$COMMUNITY_DIR/community.p12" -k "$TMP_COMMUNITY_KEYCHAIN" -P "$P12_PW" -T /usr/bin/codesign >/dev/null
    security set-key-partition-list -S apple-tool:,apple: -s -k "$TMP_KC_PW" "$TMP_COMMUNITY_KEYCHAIN" >/dev/null
    unset P12_PW TMP_KC_PW
    MAGTERM_COMMUNITY_KEYCHAIN="$TMP_COMMUNITY_KEYCHAIN"
  fi
fi
if [[ -n "${MAGTERM_COMMUNITY_KEYCHAIN:-}" ]]; then
  : "${MAGTERM_COMMUNITY_SHA1:?}"
  [[ "$MAGTERM_COMMUNITY_SHA1" =~ ^[0-9A-F]{40}$ ]]
  [[ "${MAGTERM_REQUIRE_DEVELOPER_ID:-0}" != 1 ]]
  PIN="identifier \"${BUNDLE_ID}\" and certificate leaf = H\"${MAGTERM_COMMUNITY_SHA1}\""
  codesign --force --keychain "$MAGTERM_COMMUNITY_KEYCHAIN" --sign "$MAGTERM_COMMUNITY_SHA1" --identifier "$BUNDLE_ID" -r="designated => $PIN" "$STAGE_APP"
  codesign --force --keychain "$MAGTERM_COMMUNITY_KEYCHAIN" --sign "$MAGTERM_COMMUNITY_SHA1" --identifier "$BUNDLE_ID" -r="designated => $PIN" "$TMP_BIN"
  codesign --verify --deep --strict "-R=$PIN" "$STAGE_APP"
  echo "Signed with Magterm community identity"
elif [[ -n "$SIGN_LINE" ]]; then
  SIGN_HASH="$(echo "$SIGN_LINE" | awk '{print $2}')"
  SIGN_CN="$(echo "$SIGN_LINE" | sed -E 's/.*"([^"]+)".*/\1/')"
  TEAM_ID="$(security find-certificate -c "$SIGN_CN" -p 2>/dev/null | openssl x509 -noout -subject 2>/dev/null | sed -nE 's/.*OU *= *([A-Z0-9]+).*/\1/p' | head -n 1)"
  if [[ -n "$TEAM_ID" ]]; then
    REQ="designated => identifier \"${BUNDLE_ID}\" and anchor apple generic and certificate leaf[subject.OU] = \"${TEAM_ID}\""
    codesign --force --sign "$SIGN_HASH" ${SIGN_OPTIONS[@]+"${SIGN_OPTIONS[@]}"} -r="$REQ" "$STAGE_APP"
    codesign --force --sign "$SIGN_HASH" ${SIGN_OPTIONS[@]+"${SIGN_OPTIONS[@]}"} --identifier "$BUNDLE_ID" -r="$REQ" "$TMP_BIN"
    echo "Signed ${APP_NAME}.app (Team ${TEAM_ID})"
  else
    if [[ "${MAGTERM_REQUIRE_DEVELOPER_ID:-0}" == 1 ]]; then echo "Cannot verify distribution team" >&2; exit 1; fi
    codesign --force --sign "$SIGN_HASH" "$STAGE_APP"
    codesign --force --sign "$SIGN_HASH" --identifier "$BUNDLE_ID" "$TMP_BIN"
  fi
else
  codesign --force --sign - --identifier "$BUNDLE_ID" "$STAGE_APP"
  codesign --force --sign - --identifier "$BUNDLE_ID" "$TMP_BIN"
  echo "Warning: local/ad-hoc build (TCC may re-prompt after rebuild)"
fi

codesign --verify --deep --strict "$STAGE_APP"

if [[ -w "$(dirname "$DEST_APP")" ]]; then
  if [[ -d "$DEST_APP" ]]; then
    OLD_SIG="$(codesign -d --verbose=4 "$DEST_APP" 2>&1)"
    if ! grep -qx 'Signature=adhoc' <<< "$OLD_SIG"; then
      OLD_REQ="$(codesign -d -r- "$DEST_APP" 2>&1 | sed -n 's/^designated => //p')"
      test -n "$OLD_REQ"
      if ! codesign --verify --deep --strict "-R=$OLD_REQ" "$STAGE_APP"; then
        echo "Signing identity differs from installed app; use an explicit identity migration, not local build replacement." >&2
        exit 1
      fi
    fi
  fi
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

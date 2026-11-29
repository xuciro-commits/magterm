#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT="$(pwd)/.build/desktop-dev"
APP="$ROOT/Magterm.app"
MODE="${1:-live}"
if [[ "$MODE" != live && "$MODE" != --isolated ]]; then echo "用法: $0 [live|--isolated]" >&2; exit 2; fi
PORT=18790
BASE="http://127.0.0.1:$PORT"
mkdir -p "$ROOT"
# Only stop processes launched by this script, never the production gateway.
stop_owned() {
  local file="$1" expected="$2" pid cmd
  [[ -f "$file" ]] || return 0
  pid="$(cat "$file")"
  [[ "$pid" =~ ^[0-9]+$ ]] || return 1
  cmd="$(ps -p "$pid" -o command= 2>/dev/null || true)"
  if [[ "$cmd" == "$expected"* ]]; then
    kill -TERM "$pid"
    for i in {1..50}; do kill -0 "$pid" 2>/dev/null || break; sleep .1; done
    if kill -0 "$pid" 2>/dev/null; then echo "旧预览进程仍在运行: $pid" >&2; return 1; fi
  fi
  rm -f "$file"
}
stop_owned "$ROOT/desktop.pid" "$APP/Contents/MacOS/magterm desktop"
DOMAIN="gui/$(id -u)"
LABEL="dev.magterm.desktop-preview"
launchctl bootout "$DOMAIN/$LABEL" >/dev/null 2>&1 || true
stop_owned "$ROOT/daemon.pid" "$ROOT/magterm serve"
MAGTERM_APP_PATH="$APP" scripts/package-macos-app.sh
if [[ "$MODE" == live ]]; then
  export MAGTERM_HOME="$HOME/.magterm" MAGTERM_URL="http://127.0.0.1:18780"
  BASE="$MAGTERM_URL"
  curl -fsS "$BASE/healthz"
else
cp bin/magterm "$ROOT/magterm"
if curl -fsS "$BASE/healthz" >/dev/null 2>&1; then echo "预览端口被其他进程使用" >&2; exit 1; fi
export MAGTERM_HOME="$ROOT/state" MAGTERM_URL="$BASE"
unset MAGTERM_TOKEN MAGTERM_TOKEN_FILE
# Launchd owns the preview daemon, independent of the remote execution session.
python3 - "$ROOT" "$PORT" "$LABEL" <<'PYPLIST'
import plistlib,sys
from pathlib import Path
root,port,label=sys.argv[1:]
p=Path(root)
with (p/"daemon.plist").open("wb") as f:
    plistlib.dump({"Label":label,"ProgramArguments":[str(p/"magterm"),"serve","--addr","127.0.0.1:"+port],"EnvironmentVariables":{"MAGTERM_HOME":str(p/"state"),"MAGTERM_URL":"http://127.0.0.1:"+port},"RunAtLoad":True,"StandardOutPath":str(p/"daemon.log"),"StandardErrorPath":str(p/"daemon.log")},f)
PYPLIST
launchctl bootstrap "$DOMAIN" "$ROOT/daemon.plist"
for i in {1..50}; do curl -fsS "$BASE/healthz" >/dev/null 2>&1 && break; sleep .1; done
curl -fsS "$BASE/healthz"
fi
open -n -a "$APP" --env "MAGTERM_HOME=$MAGTERM_HOME" --env "MAGTERM_URL=$MAGTERM_URL" --args desktop
for i in {1..50}; do
  pid="$(ps -axo pid=,command= | awk -v cmd="$APP/Contents/MacOS/magterm desktop" 'index($0,cmd)>0 && index($0,"awk -v")==0 {if (!p) p=$1} END {if(p)print p}')"
  if [[ -n "$pid" ]]; then echo "$pid" >"$ROOT/desktop.pid"; break; fi
  sleep .1
done
test -s "$ROOT/desktop.pid"
echo "Desktop preview PID $(cat "$ROOT/desktop.pid") · $BASE"

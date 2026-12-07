(
set -eu
umask 077
V='@VERSION@'
R='@RELEASE@'
B='@BUNDLE@'
BIN='@BIN@'
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$OS" in darwin|linux) ;; *) echo "Unsupported native OS: $OS" >&2; exit 1;; esac
ARCH="$(uname -m)"
case "$ARCH" in x86_64|amd64) ARCH=amd64;; aarch64|arm64) ARCH=arm64;; *) echo "Unsupported architecture: $ARCH" >&2; exit 1;; esac
DIR="$HOME/.local/bin"
TARGET="$DIR/$BIN"
STATE="${MAGTERM_HOME:-$HOME/.magterm}/joined_relay.json"
[ ! -L "$STATE" ] || { echo 'Refusing to replace a symlinked binding' >&2; exit 1; }
[ ! -L "$TARGET" ] || { echo 'Refusing to replace a symlinked executable' >&2; exit 1; }
mkdir -p "$DIR"
TMP="$(mktemp -d "$DIR/.magterm-install.XXXXXXXX")"
SWAPPED=0
HAD_TARGET=0
HAD_STATE=0
COMMITTED=0
cleanup() {
  rc=$?
  trap - EXIT HUP INT TERM
  if [ "$SWAPPED" = 1 ] && [ "$COMMITTED" = 0 ]; then
    if [ "$BIN" = magterm-agent ] && [ "$HAD_TARGET" = 0 ] && [ "$HAD_STATE" = 0 ] && [ -x "$TARGET" ]; then
      "$TARGET" uninstall || echo 'New endpoint service cleanup did not complete; inspect diagnostics' >&2
    fi
    if [ "$HAD_TARGET" = 1 ]; then
      mv -f "$TMP/previous" "$TARGET" || { echo "Rollback binary retained at $TMP/previous" >&2; exit 1; }
    else
      rm -f "$TARGET"
    fi
    if [ "$HAD_STATE" = 1 ]; then
      cp "$TMP/state" "$STATE" || { echo "Rollback binding retained at $TMP/state" >&2; exit 1; }
    else
      rm -f "$STATE"
    fi
    echo 'Installation failed; previous binary and binding restored' >&2
    if [ "$BIN" = magterm-agent ] && [ "$HAD_TARGET" = 1 ] && [ "$HAD_STATE" = 1 ]; then
      old_bundle="mtjoin1_$(base64 < "$TMP/state" | tr -d '\r\n=' | tr '+/' '-_')"
      "$TARGET" join --autostart "$old_bundle" || echo 'Previous endpoint restart not confirmed' >&2
    fi
  fi
  rm -rf "$TMP"
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
ASSET="@BIN@-${OS}-${ARCH}.tar.gz"
printf '%s\n' '@KEY@' > "$TMP/release.pub"
get_release() {
  base="$1"
  for f in SHA256SUMS.txt SHA256SUMS.sig "$ASSET"; do
    curl -fsSL --connect-timeout 8 --max-time 120 "$base/$f" -o "$TMP/$f" || return 1
  done
  openssl dgst -sha256 -verify "$TMP/release.pub" -signature "$TMP/SHA256SUMS.sig" "$TMP/SHA256SUMS.txt" >/dev/null || return 1
  [ "$(head -n 1 "$TMP/SHA256SUMS.txt")" = "# magterm release v$R" ] || return 1
  expected="$(awk -v f="$ASSET" '$2==f || $2=="*"f {if (++n==1) print $1} END {if(n!=1) exit 1}' "$TMP/SHA256SUMS.txt")" || return 1
  actual="$(openssl dgst -sha256 "$TMP/$ASSET")" || return 1
  [ "${actual##* }" = "$expected" ] || return 1
}
@DOWNLOAD@
mkdir "$TMP/unpacked"
tar -xzf "$TMP/$ASSET" -C "$TMP/unpacked"
C="$TMP/unpacked/@BIN@-${OS}-${ARCH}/$BIN"
[ -f "$C" ] && [ ! -L "$C" ] && [ "$("$C" version)" = "$V" ]
if [ -e "$TARGET" ]; then
  old="$("$TARGET" version)"
  case "$old" in *[!0-9.]*|'') echo 'Unidentified existing binary' >&2; exit 1;; esac
  awk -v a="$old" -v b="$V" 'BEGIN {na=split(a,x,".");nb=split(b,y,".");if(na!=3||nb!=3)exit 1;for(i=1;i<=3;i++){if(x[i]+0>y[i]+0)exit 1;if(x[i]+0<y[i]+0)exit 0}exit 0}' || { echo 'Refusing to downgrade newer installed version' >&2; exit 1; }
  cp -p "$TARGET" "$TMP/previous"
  HAD_TARGET=1
fi
if [ -e "$STATE" ]; then
  [ -f "$STATE" ] && [ ! -L "$STATE" ] || exit 1
  cp -p "$STATE" "$TMP/state"
  HAD_STATE=1
fi
cp "$C" "$TMP/next"
chmod 0755 "$TMP/next"
SWAPPED=1
mv -f "$TMP/next" "$TARGET"
"$TARGET" join --autostart "$B"
COMMITTED=1
# Authorization is independent of the successfully committed installation.
if [ -t 0 ] || [ -c /dev/tty ]; then "$TARGET" _initialize-authorization || echo "初始化授权未完成，连接保留；可从设备卡片重试。" >&2; fi
printf 'Magterm %s installed; check controller for online registration.\n' "$V"
)

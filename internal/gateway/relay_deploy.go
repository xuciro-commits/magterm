package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

type RelayHealthView = relay.HealthView

func shellWord(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\"'\"'") + "'" }

func resolveJumpNameFromCreate(v engine.NodeCreate) string {
	if j := strings.TrimSpace(v.JumpHost); j != "" {
		return j
	}
	for _, t := range v.Tags {
		if after, ok := strings.CutPrefix(strings.TrimSpace(t), "via:"); ok && strings.TrimSpace(after) != "" {
			return strings.TrimSpace(after)
		}
	}
	return ""
}

func buildSSHCommand(ctx context.Context, v engine.NodeCreate, password, remoteCmd string) (*exec.Cmd, func(), error) {
	return buildSSHCommandWithStore(ctx, nil, v, password, remoteCmd)
}

func buildSSHCommandWithStore(ctx context.Context, store *engine.Store, v engine.NodeCreate, password, remoteCmd string) (*exec.Cmd, func(), error) {
	target := strings.TrimSpace(v.SSHTarget)
	if target == "" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, " \t\r\n\x00") {
		return nil, func() {}, errors.New("SSH 地址无效")
	}
	args := []string{"-T", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=10", "-o", "ControlMaster=no", "-o", "ControlPath=none"}
	if store != nil && store.Mux != nil {
		if jump := resolveJumpNameFromCreate(v); jump != "" {
			if pc := store.Mux.ProxyCommandForJump(jump); pc != "" {
				args = append(args, "-o", "ProxyCommand="+pc)
			}
		}
	}
	if password != "" {
		args = append(args, "-o", "BatchMode=no", "-o", "PreferredAuthentications=password,keyboard-interactive", "-o", "NumberOfPasswordPrompts=1")
	} else {
		args = append(args, "-o", "BatchMode=yes")
	}
	if v.SSHConfig != "" {
		args = append(args, "-F", v.SSHConfig)
	}
	if v.SSHIdentity != "" && password == "" {
		args = append(args, "-i", v.SSHIdentity, "-o", "IdentitiesOnly=yes")
	}
	if v.SSHPort > 0 {
		args = append(args, "-p", strconv.Itoa(v.SSHPort))
	}
	args = append(args, "--", target, remoteCmd)

	cmd := exec.CommandContext(ctx, "ssh", args...)
	cleanup := func() {}
	if password != "" {
		d, err := os.MkdirTemp("", "magterm-askpass-")
		if err != nil {
			return nil, cleanup, err
		}
		cleanup = func() { _ = os.RemoveAll(d) }
		helper := filepath.Join(d, "askpass")
		if err = os.WriteFile(helper, []byte("#!/bin/sh\nprintf '%s\\n' \"$MAGTERM_SETUP_PASSWORD\"\n"), 0700); err != nil {
			cleanup()
			return nil, func() {}, err
		}
		for _, env := range os.Environ() {
			if !strings.HasPrefix(env, "SSH_ASKPASS=") && !strings.HasPrefix(env, "SSH_ASKPASS_REQUIRE=") && !strings.HasPrefix(env, "DISPLAY=") && !strings.HasPrefix(env, "MAGTERM_SETUP_PASSWORD=") {
				cmd.Env = append(cmd.Env, env)
			}
		}
		cmd.Env = append(cmd.Env, "SSH_ASKPASS="+helper, "SSH_ASKPASS_REQUIRE=force", "DISPLAY=magterm", "MAGTERM_SETUP_PASSWORD="+password)
	}
	return cmd, cleanup, nil
}

func sshRunScript(ctx context.Context, v engine.NodeCreate, password, script string) (string, error) {
	return sshRunScriptWithStore(ctx, nil, v, password, script)
}

func sshRunScriptWithStore(ctx context.Context, store *engine.Store, v engine.NodeCreate, password, script string) (string, error) {
	cmd, cleanup, err := buildSSHCommandWithStore(ctx, store, v, password, "sh -s")
	if err != nil {
		return "", err
	}
	defer cleanup()
	cmd.Stdin = strings.NewReader(script + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 240 {
			msg = msg[len(msg)-240:]
		}
		if msg != "" {
			return string(out), fmt.Errorf("SSH 远端执行失败: %s", msg)
		}
		return string(out), errors.New("SSH 连接或远端安装失败，请检查主机地址、密钥/密码与网络")
	}
	return string(out), nil
}

func sshStreamFile(ctx context.Context, v engine.NodeCreate, password, localPath, remotePath string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	remoteCmd := "umask 077 && cat > " + shellWord(remotePath)
	cmd, cleanup, err := buildSSHCommand(ctx, v, password, remoteCmd)
	if err != nil {
		return err
	}
	defer cleanup()
	cmd.Stdin = f
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("SSH 推送安装包失败: %s", msg)
		}
		return err
	}
	return nil
}

func fetchVerifiedReleaseTarball(ctx context.Context, storeDir, wantVer, goos, goarch string) (string, error) {
	asset := fmt.Sprintf("magterm-%s-%s.tar.gz", goos, goarch)
	cacheDir := filepath.Join(storeDir, "updates", "relay-cache")
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return "", err
	}
	tag := strings.TrimPrefix(strings.TrimSpace(wantVer), "v")
	baseDownload := "https://github.com/xuciro-commits/magterm/releases/latest/download"
	cachePrefix := "latest"
	if tag != "" && tag != "dev" {
		baseDownload = "https://github.com/xuciro-commits/magterm/releases/download/v" + tag
		cachePrefix = "v" + tag
	}
	cachedTar := filepath.Join(cacheDir, cachePrefix+"-"+asset)
	cachedSums := filepath.Join(cacheDir, cachePrefix+"-SHA256SUMS.txt")

	hc := &http.Client{Timeout: 45 * time.Second}
	downloadTo := func(urlStr, dst string, maxBytes int64) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
		if err != nil {
			return err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("下载 %s 返回 HTTP %d", urlStr, resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
		if err != nil {
			return err
		}
		tmp := dst + ".tmp"
		if err := os.WriteFile(tmp, raw, 0600); err != nil {
			return err
		}
		return os.Rename(tmp, dst)
	}

	verifyTar := func(tarPath, sumsPath string) error {
		sumsRaw, err := os.ReadFile(sumsPath)
		if err != nil {
			return err
		}
		var expected string
		sc := bufio.NewScanner(bytes.NewReader(sumsRaw))
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == asset {
				expected = strings.ToLower(fields[0])
				break
			}
		}
		if len(expected) != 64 {
			return fmt.Errorf("SHA256SUMS.txt 未包含 %s", asset)
		}
		b, err := os.ReadFile(tarPath)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != expected {
			return errors.New("安装包 SHA-256 校验不匹配")
		}
		return nil
	}

	if cachePrefix != "latest" {
		if verifyTar(cachedTar, cachedSums) == nil {
			return cachedTar, nil
		}
	}
	if err := downloadTo(baseDownload+"/SHA256SUMS.txt", cachedSums, 1<<20); err != nil && cachePrefix != "latest" {
		// Fallback to releases/latest if current local build version isn't tagged yet on GitHub.
		baseDownload = "https://github.com/xuciro-commits/magterm/releases/latest/download"
		if err2 := downloadTo(baseDownload+"/SHA256SUMS.txt", cachedSums, 1<<20); err2 != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	if err := downloadTo(baseDownload+"/"+asset, cachedTar, 64<<20); err != nil {
		return "", err
	}
	if err := verifyTar(cachedTar, cachedSums); err != nil {
		_ = os.Remove(cachedTar)
		return "", err
	}
	return cachedTar, nil
}

func enrollSSHKey(ctx context.Context, store *engine.Store, v *engine.NodeCreate, password string) error {
	if password == "" {
		return nil
	}
	dir, err := os.MkdirTemp(store.Dir, "ssh-device-")
	if err != nil {
		return err
	}
	keyPath := filepath.Join(dir, "id_ed25519")
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	if err = exec.CommandContext(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "magterm-"+v.Name, "-f", keyPath).Run(); err != nil {
		return err
	}
	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		return err
	}
	pubLine := strings.TrimSpace(string(pub))
	script := `set -eu; umask 077; mkdir -p "$HOME/.ssh"; touch "$HOME/.ssh/authorized_keys"; chmod 600 "$HOME/.ssh/authorized_keys"; key=` + shellWord(pubLine) + `; grep -Fqx -- "$key" "$HOME/.ssh/authorized_keys" || printf '%s\n' "$key" >> "$HOME/.ssh/authorized_keys"`
	if _, err = sshRunScriptWithStore(ctx, store, *v, password, script); err != nil {
		psKey := strings.ReplaceAll(pubLine, "'", "''")
		psEnroll := fmt.Sprintf(`$ErrorActionPreference='Stop'; $k='%s'; $d=Join-Path $HOME '.ssh'; New-Item -ItemType Directory -Force -Path $d | Out-Null; $f=Join-Path $d 'authorized_keys'; if (-not (Test-Path $f) -or -not ((Get-Content $f -ErrorAction SilentlyContinue) -contains $k)) { Add-Content -Path $f -Value $k -Encoding Ascii }; if (([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { $ad=Join-Path $env:ProgramData 'ssh'; if (Test-Path $ad) { $af=Join-Path $ad 'administrators_authorized_keys'; if (-not (Test-Path $af) -or -not ((Get-Content $af -ErrorAction SilentlyContinue) -contains $k)) { Add-Content -Path $af -Value $k -Encoding Ascii }; icacls.exe $af /inheritance:r /grant '*S-1-5-18:(F)' /grant '*S-1-5-32-544:(F)' | Out-Null } }`, psKey)
		wCmd, cleanup, bErr := buildSSHCommandWithStore(ctx, store, *v, password, `powershell -NoLogo -NoProfile -NonInteractive -Command "`+strings.ReplaceAll(psEnroll, `"`, `\"`)+`"`)
		if bErr != nil {
			return err
		}
		_, wErr := wCmd.CombinedOutput()
		cleanup()
		if wErr != nil {
			return err
		}
	}
	v.SSHIdentity = keyPath
	ok = true
	return nil
}

var relayDeployMu sync.Mutex

type relayDeployInput struct {
	Node      string `json:"node,omitempty"`
	SSHTarget string `json:"ssh_target,omitempty"`
	SSHPort   int    `json:"ssh_port,omitempty"`
	Password  string `json:"password,omitempty"`
	Host      string `json:"host,omitempty"`
	Port      int    `json:"port,omitempty"`
}

func inferHostFromSSHTarget(target string) string {
	t := strings.TrimSpace(target)
	if _, after, ok := strings.Cut(t, "@"); ok {
		t = after
	}
	if h, _, err := net.SplitHostPort(t); err == nil && h != "" {
		return h
	}
	return t
}

func (s Server) deployRelayOverSSH(ctx context.Context, in relayDeployInput) (RelayHealthView, []string, error) {
	relayDeployMu.Lock()
	defer relayDeployMu.Unlock()

	port := in.Port
	if port == 0 {
		port = DefaultEmbeddedRelayPort
	}
	if port < 1024 || port > 65535 {
		return RelayHealthView{}, nil, errors.New("中继端口须在 1024–65535 之间")
	}

	var target engine.NodeCreate
	if strings.TrimSpace(in.Node) != "" {
		n, err := s.Store.Node(strings.TrimSpace(in.Node))
		if err != nil || !n.IsNativeSSH() {
			return RelayHealthView{}, nil, errors.New("所选节点不是有效的 SSH 服务器")
		}
		target = engine.NodeCreate{
			SSHTarget:   n.SSHTarget,
			SSHPort:     n.SSHPort,
			SSHIdentity: n.SSHIdentity,
			SSHConfig:   n.SSHConfig,
		}
	} else {
		target = engine.NodeCreate{
			SSHTarget: strings.TrimSpace(in.SSHTarget),
			SSHPort:   in.SSHPort,
		}
	}
	if target.SSHTarget == "" {
		return RelayHealthView{}, nil, errors.New("请填写目标 SSH 服务器地址")
	}

	wantVer := strings.TrimPrefix(strings.TrimSpace(engine.Version), "v")
	steps := []string{"1. 通过 SSH 连接目标服务器并检查现网中继版本"}

	probeScript := fmt.Sprintf(`set -eu
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) echo "UNSUPPORTED_ARCH:$ARCH" >&2; exit 1 ;;
esac
IS_ROOT_SYSTEMD=0
if command -v systemctl >/dev/null 2>&1 && [ "$(id -u)" -eq 0 ]; then
  IS_ROOT_SYSTEMD=1
  BIN="/usr/local/lib/magterm-relay/magterm"
else
  BIN="$HOME/.local/bin/magterm-relay-bin"
fi
CUR_VER=""
if [ -x "$BIN" ]; then
  CUR_VER="$("$BIN" --version 2>/dev/null | head -n 1 | tr -d ' \r\n' || true)"
fi
WANT_VER=%s
NEED_PUSH=0
if [ "$CUR_VER" != "$WANT_VER" ]; then
  TMP="$(mktemp -d)"
  URL="https://github.com/xuciro-commits/magterm/releases/download/v${WANT_VER}/magterm-${OS}-${ARCH}.tar.gz"
  if [ -z "$WANT_VER" ] || [ "$WANT_VER" = "dev" ]; then
    URL="https://github.com/xuciro-commits/magterm/releases/latest/download/magterm-${OS}-${ARCH}.tar.gz"
  fi
  if curl -fsSL --connect-timeout 6 --max-time 18 "$URL" -o "$TMP/mt.tgz" 2>/dev/null || \
     curl -fsSL --connect-timeout 6 --max-time 18 "https://github.com/xuciro-commits/magterm/releases/latest/download/magterm-${OS}-${ARCH}.tar.gz" -o "$TMP/mt.tgz" 2>/dev/null; then
    tar -xzf "$TMP/mt.tgz" -C "$TMP"
    FOUND="$(find "$TMP" -type f -name magterm | head -n 1)"
    mkdir -p "$(dirname "$BIN")"
    chmod 0755 "$(dirname "$BIN")" 2>/dev/null || true
    install -m 0755 "$FOUND" "${BIN}.new"
    mv -f "${BIN}.new" "$BIN"
  else
    NEED_PUSH=1
  fi
  rm -rf "$TMP"
fi
printf 'MAGTERM_PROBE|%%s|%%s|%%s|%%d\n' "$OS" "$ARCH" "$CUR_VER" "$NEED_PUSH"
`, shellWord(wantVer))

	probeOut, err := sshRunScript(ctx, target, in.Password, probeScript)
	if err != nil {
		return RelayHealthView{}, steps, err
	}

	var remoteOS, remoteArch, curVer string
	needPush := false
	sc := bufio.NewScanner(strings.NewReader(probeOut))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "MAGTERM_PROBE|") {
			parts := strings.Split(line, "|")
			if len(parts) >= 5 {
				remoteOS = parts[1]
				remoteArch = parts[2]
				curVer = parts[3]
				needPush = parts[4] == "1"
			}
		}
	}
	if remoteOS == "" || remoteArch == "" {
		return RelayHealthView{}, steps, errors.New("无法识别远端服务器系统架构")
	}

	if needPush {
		steps = append(steps, "2. 远端直连 GitHub 超时，已切换本机 SHA-256 验签缓存直推安装包")
		localTar, err := fetchVerifiedReleaseTarball(ctx, s.Store.Dir, wantVer, remoteOS, remoteArch)
		if err != nil {
			return RelayHealthView{}, steps, fmt.Errorf("本机获取官方中继安装包失败: %w", err)
		}
		remoteTmpTar := fmt.Sprintf("/tmp/magterm-relay-%d.tgz", time.Now().UnixNano())
		if err := sshStreamFile(ctx, target, in.Password, localTar, remoteTmpTar); err != nil {
			return RelayHealthView{}, steps, err
		}
		installFromPush := fmt.Sprintf(`set -eu
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP" %s' EXIT
tar -xzf %s -C "$TMP"
FOUND="$(find "$TMP" -type f -name magterm | head -n 1)"
if command -v systemctl >/dev/null 2>&1 && [ "$(id -u)" -eq 0 ]; then
  BIN="/usr/local/lib/magterm-relay/magterm"
  install -d -m 0755 /usr/local/lib/magterm-relay
else
  BIN="$HOME/.local/bin/magterm-relay-bin"
  mkdir -p "$HOME/.local/bin"
fi
install -m 0755 "$FOUND" "${BIN}.new"
mv -f "${BIN}.new" "$BIN"
`, shellWord(remoteTmpTar), shellWord(remoteTmpTar))
		if _, err := sshRunScript(ctx, target, in.Password, installFromPush); err != nil {
			return RelayHealthView{}, steps, err
		}
	} else if curVer == wantVer && curVer != "" {
		steps = append(steps, fmt.Sprintf("2. 远端已是最新 v%s 二进制，保留既有公钥钉扎重启校验", curVer))
	} else {
		steps = append(steps, fmt.Sprintf("2. 已升级远端中继二进制（%s → v%s）并保留既有公钥钉扎", emptyOr(curVer, "首次安装"), wantVer))
	}

	startScript := fmt.Sprintf(`set -eu
umask 077
if command -v systemctl >/dev/null 2>&1 && [ "$(id -u)" -eq 0 ]; then
  BIN="/usr/local/lib/magterm-relay/magterm"
  DL_ARG=""
  if [ -d /opt/magpiper-dl ]; then
    chmod -R a+rX /opt/magpiper-dl 2>/dev/null || true
    DL_ARG=" --dl-dir /opt/magpiper-dl"
  fi
  cat > /etc/systemd/system/magterm-relay.service <<UNIT
# Managed by Magterm personal relay
[Unit]
Description=Magterm Personal HTTPS Relay (Unified Magterm + Magpiper v2)
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
DynamicUser=yes
StateDirectory=magterm-relay
StateDirectoryMode=0700
ExecStart=${BIN} relay --addr :%d --tls-state /var/lib/magterm-relay/identity${DL_ARG}
LimitNOFILE=65535
Restart=always
RestartSec=2
NoNewPrivileges=yes
PrivateTmp=yes
ProtectSystem=strict
ProtectHome=yes
UMask=0077
[Install]
WantedBy=multi-user.target
UNIT
  systemctl daemon-reload
  systemctl enable --now magterm-relay.service
  systemctl restart magterm-relay.service
  PIN_PATHS="/var/lib/private/magterm-relay/identity/public-pin /var/lib/magterm-relay/identity/public-pin"
else
  BIN="$HOME/.local/bin/magterm-relay-bin"
  mkdir -p "$HOME/.magterm-relay/tls"
  pkill -f "relay --addr :%d" 2>/dev/null || true
  nohup "$BIN" relay --addr :%d --tls-state "$HOME/.magterm-relay/tls" >"$HOME/.magterm-relay/relay.log" 2>&1 </dev/null &
  PIN_PATHS="$HOME/.magterm-relay/tls/public-pin"
fi
PIN=""
for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do
  for p in $PIN_PATHS; do
    if [ -s "$p" ]; then
      PIN="$(tr -d ' \r\n' < "$p")"
      break
    fi
  done
  if [ -n "$PIN" ]; then
    break
  fi
  sleep 0.3
done
PUB_IP="$(curl -4 -fsSL --max-time 3 https://api.ipify.org 2>/dev/null || true)"
printf 'MAGTERM_RELAY_RESULT|%%s|%%s\n' "$PIN" "$PUB_IP"
`, port, port, port)

	out, err := sshRunScript(ctx, target, in.Password, startScript)
	if err != nil {
		return RelayHealthView{}, steps, err
	}

	var pin, detectedIP string
	sc2 := bufio.NewScanner(strings.NewReader(out))
	for sc2.Scan() {
		line := strings.TrimSpace(sc2.Text())
		if strings.HasPrefix(line, "MAGTERM_RELAY_RESULT|") {
			parts := strings.Split(line, "|")
			if len(parts) >= 2 {
				pin = parts[1]
			}
			if len(parts) >= 3 {
				detectedIP = parts[2]
			}
		}
	}
	if !strings.HasPrefix(pin, "pk_") {
		return RelayHealthView{}, steps, errors.New("远端中继未返回有效 #pk_ 公钥钉扎")
	}

	pubHost := strings.TrimSpace(in.Host)
	if pubHost == "" {
		fallback := inferHostFromSSHTarget(target.SSHTarget)
		if net.ParseIP(fallback) != nil {
			pubHost = fallback
		} else if detectedIP != "" {
			pubHost = strings.TrimSpace(detectedIP)
		} else {
			pubHost = fallback
		}
	}
	fullURL := "https://" + net.JoinHostPort(pubHost, strconv.Itoa(port)) + "#" + pin
	steps = append(steps, "3. 验证公网 HTTPS 钉扎通道可达性")

	var health RelayHealthView
	for i := 0; i < 6; i++ {
		health = relay.ProbeHealth(ctx, fullURL)
		if health.Online {
			break
		}
		time.Sleep(400 * time.Millisecond)
	}
	if !health.Online {
		return health, steps, fmt.Errorf("远端服务已启动，但从本机连接 %s:%d 失败（请检查云服务器安全组 TCP %d 端口）", pubHost, port, port)
	}
	if err := s.Store.SetRelayAddress(fullURL); err != nil {
		return health, steps, err
	}
	if s.MCPIngress != nil {
		s.MCPIngress.Reconcile()
	}
	steps = append(steps, "4. 已验证连通并设为默认公网中继")
	return health, steps, nil
}

func emptyOr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return "v" + strings.TrimPrefix(s, "v")
}

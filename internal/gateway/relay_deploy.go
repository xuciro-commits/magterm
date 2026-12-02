package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

type RelayHealthView struct {
	Address      string `json:"address"`
	Online       bool   `json:"online"`
	State        string `json:"state"`
	LatencyMs    int64  `json:"latency_ms"`
	Version      string `json:"version,omitempty"`
	OnlineAgents int    `json:"online_agents"`
	Message      string `json:"message,omitempty"`
}

func probeRelayHealth(ctx context.Context, rawAddr string) RelayHealthView {
	addr := strings.TrimSpace(rawAddr)
	if addr == "" {
		return RelayHealthView{State: "unconfigured", Message: "尚未配置公网中继"}
	}
	norm, err := relay.ValidateAddress(addr)
	if err != nil {
		return RelayHealthView{Address: addr, State: "error", Message: err.Error()}
	}
	client, base, err := relay.HTTPClient(norm, 5*time.Second)
	if err != nil {
		return RelayHealthView{Address: norm, State: "error", Message: err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
	if err != nil {
		return RelayHealthView{Address: norm, State: "error", Message: err.Error()}
	}
	t0 := time.Now()
	resp, err := client.Do(req)
	rtt := time.Since(t0).Milliseconds()
	if err != nil {
		return RelayHealthView{Address: norm, State: "offline", LatencyMs: rtt, Message: "中继不可达: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return RelayHealthView{Address: norm, State: "error", LatencyMs: rtt, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	var payload struct {
		Status       string `json:"status"`
		Version      string `json:"version"`
		OnlineAgents int    `json:"online_agents"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	return RelayHealthView{
		Address:      norm,
		Online:       true,
		State:        "online",
		LatencyMs:    rtt,
		Version:      payload.Version,
		OnlineAgents: payload.OnlineAgents,
		Message:      fmt.Sprintf("在线 · %dms", rtt),
	}
}

func shellWord(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\"'\"'") + "'" }

func sshRunScript(ctx context.Context, v engine.NodeCreate, password, script string) (string, error) {
	target := strings.TrimSpace(v.SSHTarget)
	if target == "" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, " \t\r\n\x00") {
		return "", errors.New("SSH 地址无效")
	}
	args := []string{"-T", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=10", "-o", "ControlMaster=no", "-o", "ControlPath=none"}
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
	args = append(args, "--", target, "sh -s")

	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = strings.NewReader(script + "\n")
	if password != "" {
		d, err := os.MkdirTemp("", "magterm-askpass-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(d)
		helper := filepath.Join(d, "askpass")
		if err = os.WriteFile(helper, []byte("#!/bin/sh\nprintf '%s\\n' \"$MAGTERM_SETUP_PASSWORD\"\n"), 0700); err != nil {
			return "", err
		}
		for _, env := range os.Environ() {
			if !strings.HasPrefix(env, "SSH_ASKPASS=") && !strings.HasPrefix(env, "SSH_ASKPASS_REQUIRE=") && !strings.HasPrefix(env, "DISPLAY=") && !strings.HasPrefix(env, "MAGTERM_SETUP_PASSWORD=") {
				cmd.Env = append(cmd.Env, env)
			}
		}
		cmd.Env = append(cmd.Env, "SSH_ASKPASS="+helper, "SSH_ASKPASS_REQUIRE=force", "DISPLAY=magterm", "MAGTERM_SETUP_PASSWORD="+password)
	}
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

func enrollSSHKey(ctx context.Context, storeDir string, v *engine.NodeCreate, password string) error {
	if password == "" {
		return nil
	}
	dir, err := os.MkdirTemp(storeDir, "ssh-device-")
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
	script := `set -eu; umask 077; mkdir -p "$HOME/.ssh"; touch "$HOME/.ssh/authorized_keys"; chmod 600 "$HOME/.ssh/authorized_keys"; key=` + shellWord(strings.TrimSpace(string(pub))) + `; grep -Fqx -- "$key" "$HOME/.ssh/authorized_keys" || printf '%s\n' "$key" >> "$HOME/.ssh/authorized_keys"`
	if _, err = sshRunScript(ctx, *v, password, script); err != nil {
		return err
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

	steps := []string{"1. 通过 SSH 连接目标服务器并准备运行目录"}
	deployScript := fmt.Sprintf(`set -eu
umask 077
mkdir -p "$HOME/.local/bin" "$HOME/.magterm-relay/tls"
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) echo "UNSUPPORTED_ARCH:$ARCH" >&2; exit 1 ;;
esac
BIN="$HOME/.local/bin/magterm-relay-bin"
if ! [ -x "$BIN" ]; then
  TMP="$(mktemp -d)"
  trap 'rm -rf "$TMP"' EXIT
  URL="https://github.com/xuciro-commits/magterm/releases/latest/download/magterm-${OS}-${ARCH}.tar.gz"
  curl -fsSL "$URL" -o "$TMP/mt.tgz"
  tar -xzf "$TMP/mt.tgz" -C "$TMP"
  FOUND="$(find "$TMP" -type f -name magterm | head -n 1)"
  cp "$FOUND" "$BIN"
  chmod 0755 "$BIN"
fi
if command -v systemctl >/dev/null 2>&1 && [ "$(id -u)" -eq 0 ]; then
  cat > /etc/systemd/system/magterm-relay.service <<UNIT
[Unit]
Description=Magterm Stateless E2EE Blind Relay
After=network-online.target

[Service]
Type=simple
ExecStart=$BIN relay --addr :%d --tls-state $HOME/.magterm-relay/tls
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
UNIT
  systemctl daemon-reload
  systemctl enable --now magterm-relay.service
  systemctl restart magterm-relay.service
else
  pkill -f "relay --addr :%d" 2>/dev/null || true
  nohup "$BIN" relay --addr :%d --tls-state "$HOME/.magterm-relay/tls" >"$HOME/.magterm-relay/relay.log" 2>&1 </dev/null &
fi
for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do
  if [ -s "$HOME/.magterm-relay/tls/public-pin" ]; then
    break
  fi
  sleep 0.3
done
PIN="$(tr -d ' \r\n' < "$HOME/.magterm-relay/tls/public-pin")"
PUB_IP="$(curl -4 -fsSL --max-time 3 https://api.ipify.org 2>/dev/null || true)"
printf 'MAGTERM_RELAY_RESULT|%%s|%%s\n' "$PIN" "$PUB_IP"
`, port, port, port)

	out, err := sshRunScript(ctx, target, in.Password, deployScript)
	if err != nil {
		return RelayHealthView{}, steps, err
	}
	steps = append(steps, "2. 已安装独立盲中继服务并生成自续期公钥钉扎")

	var pin, detectedIP string
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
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
		pubHost = strings.TrimSpace(detectedIP)
	}
	if pubHost == "" || net.ParseIP(pubHost) == nil {
		fallback := inferHostFromSSHTarget(target.SSHTarget)
		if pubHost == "" {
			pubHost = fallback
		}
	}
	fullURL := "https://" + net.JoinHostPort(pubHost, strconv.Itoa(port)) + "#" + pin
	steps = append(steps, "3. 验证公网 HTTPS 钉扎通道可达性")

	var health RelayHealthView
	for i := 0; i < 6; i++ {
		health = probeRelayHealth(ctx, fullURL)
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
	steps = append(steps, "4. 已验证连通并设为默认公网中继")
	return health, steps, nil
}

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
	"magterm/scripts/signing"
)

const defaultRelayPort = 18444

var relayDeployMu sync.Mutex

type relayDeployInput struct {
	Node      string `json:"node"`
	SSHTarget string `json:"ssh_target"`
	SSHPort   int    `json:"ssh_port"`
	Password  string `json:"password"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
}

func relayDeployTarget(s Server, v relayDeployInput) (engine.NodeCreate, error) {
	if v.Node != "" {
		if v.SSHTarget != "" || v.SSHPort != 0 || v.Password != "" {
			return engine.NodeCreate{}, errors.New("已有 SSH 设备无需重复输入凭据")
		}
		n, e := s.Store.Node(v.Node)
		if e != nil {
			return engine.NodeCreate{}, e
		}
		if !n.IsNativeSSH() {
			return engine.NodeCreate{}, errors.New("请选择可直连的 SSH 服务器")
		}
		return engine.NodeCreate{SSHTarget: n.SSHTarget, SSHPort: n.SSHPort, SSHConfig: n.SSHConfig, SSHIdentity: n.SSHIdentity}, nil
	}
	n := engine.NodeCreate{SSHTarget: v.SSHTarget, SSHPort: v.SSHPort}
	_, e := sshSetupArgs(n, v.Password != "")
	return n, e
}

func relayPublicHost(ctx context.Context, n engine.NodeCreate, override string) (string, error) {
	host := strings.TrimSpace(override)
	if host == "" {
		args, e := sshSetupArgs(n, false)
		if e != nil {
			return "", e
		}
		args = append([]string{"-G"}, args[:len(args)-1]...)
		out, e := exec.CommandContext(ctx, "ssh", args...).Output()
		if e != nil {
			return "", errors.New("无法解析 SSH 主机地址，请在高级选项填写公网 IP 或域名")
		}
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "hostname ") {
				host = strings.TrimSpace(strings.TrimPrefix(line, "hostname "))
				break
			}
		}
	}
	// Validate a literal IP or DNS name, not URL syntax or a shell expression.
	if net.ParseIP(host) == nil {
		if len(host) == 0 || len(host) > 253 || strings.ContainsAny(host, ":/\\@?#% \t\r\n") {
			return "", errors.New("请填写有效的公网 IP 或域名")
		}
		for _, part := range strings.Split(host, ".") {
			if len(part) == 0 || len(part) > 63 || part[0] == '-' || part[len(part)-1] == '-' {
				return "", errors.New("公网主机名无效")
			}
			for _, c := range part {
				if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
					return "", errors.New("公网主机名无效")
				}
			}
		}
	}
	return host, nil
}

// Explicit Linux installation. Never overwrite another product, service or
// unknown listener. The unit uses a dedicated dynamic user and private state.
func relayDeployScript(port int, options ...string) string {
	mode := "remote"
	payload := ""
	if len(options) > 0 {
		mode = options[0]
	}
	if len(options) > 1 {
		payload = options[1]
	}
	pub, e := signing.PublicKeyPEM()
	if e != nil {
		panic(e)
	}
	return "sh -s -- " + shellWord(engine.Version) + " " + shellWord(strconv.Itoa(port)) + " " + shellWord(pub) + " " + shellWord(mode) + " <<'MAGTERM_RELAY_INSTALL'\n" + `set -eu
umask 077
version="$1"; port="$2"; release_key="$3"; mode="$4"
step(){ printf 'MAGTERM_STEP:%s\n' "$1"; }
fail(){ printf 'MAGTERM_ERROR:%s\n' "$1"; exit 1; }
step ssh
[ "$(uname -s)" = Linux ] || fail "仅支持 Linux systemd 公网服务器"
[ "$(id -u)" = 0 ] || fail "安装系统服务需要已有管理员 SSH 账号（root）"
command -v systemctl >/dev/null || fail "服务器未运行 systemd"
case "$(uname -m)" in aarch64|arm64) arch=arm64;; x86_64|amd64) arch=amd64;; *) fail "不支持的 CPU 架构";; esac
for tool in openssl sha256sum tar flock ss base64; do command -v "$tool" >/dev/null || fail "缺少必要工具：$tool"; done
exec 9>/run/lock/magterm-relay-install.lock
flock -n 9 || fail "已有中继部署任务正在运行，请稍后重试"
dir=/usr/local/lib/magterm-relay
unit=/etc/systemd/system/magterm-relay.service
state=/var/lib/magterm-relay
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT HUP INT TERM
cat > "$tmp/unit" <<UNIT
# Managed by Magterm personal relay
[Unit]
Description=Magterm Personal HTTPS Relay
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
DynamicUser=yes
StateDirectory=magterm-relay
StateDirectoryMode=0700
ExecStart=/usr/local/lib/magterm-relay/magterm relay --addr :$port --tls-state /var/lib/magterm-relay/identity
Restart=on-failure
RestartSec=2
NoNewPrivileges=yes
PrivateTmp=yes
ProtectSystem=strict
ProtectHome=yes
UMask=0077
[Install]
WantedBy=multi-user.target
UNIT
step environment
if [ -e "$unit" ]; then
 cmp -s "$tmp/unit" "$unit" || fail "已有不同的 Magterm 中继配置；不会覆盖，请检查现有服务"
 [ -x "$dir/magterm" ] || fail "已有中继服务但二进制缺失，请检查服务"
 step reuse
 # Reuse the installed identity and service on retries; never restart live connections.
 systemctl is-enabled --quiet magterm-relay.service || systemctl enable magterm-relay.service
 systemctl is-active --quiet magterm-relay.service || systemctl start magterm-relay.service
else
 [ ! -e "$state" ] && [ ! -e /var/lib/private/magterm-relay ] || fail "已有中继身份但系统服务缺失；为保护身份与数据，不覆盖"
 if [ -e "$dir" ]; then
  [ -d "$dir" ] && [ ! -L "$dir" ] && [ -f "$dir/.managed-install" ] && [ "$(cat "$dir/.managed-install")" = "magterm-personal-relay-v1" ] || fail "已有未知安装目录，不覆盖"
 fi
 if ss -H -lnt "sport = :$port" | grep -q .; then fail "目标端口已被占用，不会覆盖现有服务"; fi
 if [ "$mode" = probe ]; then
  printf 'MAGTERM_ARCH:%s\n' "$arch"
  exit 0
 fi
 asset="magterm-linux-$arch.tar.gz"
 if [ "$mode" = upload ]; then
  step upload
  ` + payload + `
 else
  step download
  command -v curl >/dev/null || fail "远端缺少 curl，本机也无法获取制品"
 base="https://github.com/xuciro-commits/magterm/releases/download/v$version"
 curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 60 "$base/$asset" -o "$tmp/$asset" || fail "服务器无法下载正式发行制品"
 for f in SHA256SUMS.txt SHA256SUMS.sig; do curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 30 "$base/$f" -o "$tmp/$f" || fail "无法下载签名清单"; done
 fi
 step verify
 printf '%s\n' "$release_key" > "$tmp/release.pub"
 openssl dgst -sha256 -verify "$tmp/release.pub" -signature "$tmp/SHA256SUMS.sig" "$tmp/SHA256SUMS.txt" >/dev/null || fail "发行签名无效"
 [ "$(head -n 1 "$tmp/SHA256SUMS.txt")" = "# magterm release v$version" ] || fail "发行版本签名不匹配"
 expected=$(awk -v a="$asset" '$2==a || $2=="*"a {print $1}' "$tmp/SHA256SUMS.txt")
 [ "${#expected}" = 64 ] && [ "$(sha256sum "$tmp/$asset" | awk '{print $1}')" = "$expected" ] || fail "发行制品校验失败"
 tar -xzf "$tmp/$asset" -C "$tmp" "magterm-linux-$arch/magterm"
 [ "$("$tmp/magterm-linux-$arch/magterm" --version)" = "$version" ] || fail "发行二进制版本不符"
 [ "$("$tmp/magterm-linux-$arch/magterm" relay --capabilities)" = managed-tls-v1 ] || fail "签名发行制品缺少自动 HTTPS 能力，请检查发行版本"
 step install
 install -d -m 0755 "$dir"
 printf '%s\n' magterm-personal-relay-v1 > "$dir/.managed-install"
 install -m 0755 "$tmp/magterm-linux-$arch/magterm" "$dir/magterm"
 install -m 0644 "$tmp/unit" "$unit"
 systemctl daemon-reload
 step service
 systemctl enable --now magterm-relay.service || fail "中继服务启动失败；已保留安装，供检查和重试"
fi
i=0
while [ "$i" -lt 30 ]; do
 if systemctl is-active --quiet magterm-relay.service && [ -s "$state/identity/public-pin" ]; then
  step identity
  printf 'MAGTERM_PIN:%s\n' "$(cat "$state/identity/public-pin")"
  exit 0
 fi
 i=$((i+1)); sleep 1
done
fail "中继服务未生成公钥，请检查 systemctl status magterm-relay"
MAGTERM_RELAY_INSTALL
`
}

func (s Server) deployRelay(ctx context.Context, v relayDeployInput, report ...func(string)) (string, error) {
	emit := func(stage string) {
		for _, fn := range report {
			if fn != nil {
				fn(stage)
			}
		}
	}
	if !relayDeployMu.TryLock() {
		return "", errors.New("已有公网中继部署正在运行")
	}
	defer relayDeployMu.Unlock()
	if v.Port == 0 {
		v.Port = defaultRelayPort
	}
	if v.Port < 1024 || v.Port > 65535 {
		return "", errors.New("中继端口必须在 1024–65535")
	}
	emit("resolve")
	n, e := relayDeployTarget(s, v)
	if e != nil {
		return "", e
	}
	host, e := relayPublicHost(ctx, n, v.Host)
	if e != nil {
		return "", e
	}
	emit("connecting")
	run := func(script string, repeat bool) (string, error) {
		return runSSHSetupOutput(ctx, n, v.Password, script, true, func(line string) {
			if code, ok := strings.CutPrefix(line, "MAGTERM_STEP:"); ok {
				switch code {
				case "ssh", "environment":
					if !repeat {
						emit(code)
					}
				case "reuse", "download", "upload", "verify", "install", "service", "identity":
					emit(code)
				}
			}
		})
	}
	out, e := run(relayDeployScript(v.Port, "probe"), false)
	if e == nil {
		arch := ""
		for _, line := range strings.Split(out, "\n") {
			if a, ok := strings.CutPrefix(line, "MAGTERM_ARCH:"); ok {
				arch = a
			}
		}
		if arch != "" {
			a, err := prepareRelayArtifact(ctx, s.Store.Dir, arch, emit)
			if err == nil {
				emit("transfer")
				out, e = run(relayDeployScript(v.Port, "upload", a.shellPayload()), true)
			} else {
				var network relayDownloadError
				if !errors.As(err, &network) || ctx.Err() != nil {
					return "", err
				}
				emit("remote_fallback")
				out, e = run(relayDeployScript(v.Port, "remote"), true)
			}
		}
	}
	if e != nil {
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "MAGTERM_ERROR:") {
				return "", errors.New(strings.TrimPrefix(line, "MAGTERM_ERROR:"))
			}
		}
		return "", errors.New("SSH 部署失败；请确认已验证 SSH 主机指纹、管理员权限及服务器网络")
	}
	pin := ""
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "MAGTERM_PIN:") {
			pin = strings.TrimPrefix(line, "MAGTERM_PIN:")
		}
	}
	if pin == "" {
		return "", errors.New("服务器没有返回可信中继公钥")
	}
	addr, e := relay.ValidateAddress("https://" + net.JoinHostPort(host, strconv.Itoa(v.Port)) + "#" + pin)
	if e != nil {
		return "", e
	}
	if old := s.relayAddress(); old != "" {
		prev, p, e := relay.ParseAddress(old)
		next, _, _ := relay.ParseAddress(addr)
		if e == nil && prev.String() == next.String() && p != "" && p != pin {
			return "", errors.New("中继公钥已变化；不会自动替换现有信任")
		}
	}
	emit("public")
	status, e := probeRelay(ctx, addr)
	if e != nil {
		return "", fmt.Errorf("服务器已部署，但 %s:%d 未通过 HTTPS 身份及可达性验证；请检查云安全组、防火墙或公网地址后重试。已保留服务，未更改中继配置", host, v.Port)
	}
	emit("register")
	saved, e := s.persistRelayAddress(addr)
	if e != nil {
		return "", errors.New("中继已通过公网验证，但本机保存配置失败；请重试")
	}
	s.Store.RelayStatus.Remember(status)
	emit("done")
	return saved, nil
}

func (s Server) registerRelayDeploy(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/device-relay/deploy", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var v relayDeployInput
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		// This long-running operation alone may exceed the usual console deadline.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(250 * time.Second))
		ctx, cancel := context.WithTimeout(r.Context(), 300*time.Second)
		defer cancel()
		if r.Header.Get("Accept") == "application/x-ndjson" {
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.Header().Set("Cache-Control", "no-store")
			enc := json.NewEncoder(w)
			ctrl := http.NewResponseController(w)
			send := func(v map[string]any) {
				if ctx.Err() == nil {
					if enc.Encode(v) != nil || ctrl.Flush() != nil {
						cancel()
					}
				}
			}
			addr, e := s.deployRelay(ctx, v, func(stage string) { send(map[string]any{"stage": stage}) })
			if e != nil {
				_ = enc.Encode(map[string]any{"error": e.Error()})
				_ = ctrl.Flush()
				return
			}
			send(map[string]any{"address": addr, "online": true})
			return
		}
		addr, e := s.deployRelay(ctx, v)
		respond(w, map[string]any{"address": addr, "online": e == nil}, e)
	}))
}

package gateway

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/scripts/signing"
)

func shellWord(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\"'\"'") + "'" }

// One version-pinned bootstrap, used verbatim by both SSH and copy/paste.
// The signed manifest is verified against the embedded public release root before extraction.
func deviceBootstrap(hub string, v engine.DeviceInvite) string {
	return deviceBootstrapMode(hub, v, nil, false)
}

func deviceBootstrapArtifact(hub string, v engine.DeviceInvite, artifact *relayArtifact) string {
	return deviceBootstrapMode(hub, v, artifact, false)
}

func deviceBootstrapMode(hub string, v engine.DeviceInvite, artifact *relayArtifact, existingOnly bool) string {
	pub, e := signing.PublicKeyPEM()
	if e != nil {
		panic(e)
	}
	delivery := `base="https://github.com/xuciro-commits/magterm/releases/download/v$version"
  curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 120 "$base/$asset" -o "$tmp/$asset"
  curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 30 "$base/SHA256SUMS.txt" -o "$tmp/SHA256SUMS.txt"
  curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 30 "$base/SHA256SUMS.sig" -o "$tmp/SHA256SUMS.sig"`
	if artifact != nil {
		delivery = artifact.shellPayload()
	}
	if existingOnly {
		delivery = `fail "已探测的兼容执行器不再可用；请重新确认，未安装或切换执行器"`
	}
	script := `set -eu
umask 077
version="$1"
hub="$2"
name="$3"
role="$4"
release_key="$5"
code="$6"
fail(){ printf '%s\n' "$1" >&2; exit 1; }
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$(uname -m)" in arm64|aarch64) arch=arm64;; x86_64|amd64) arch=amd64;; *) echo "Unsupported CPU architecture" >&2; exit 1;; esac
case "$os" in darwin|linux) ;; *) echo "Unsupported operating system" >&2; exit 1;; esac
bin=$(command -v magterm 2>/dev/null || true)
if [ -z "$bin" ] && [ -x "$HOME/.local/bin/magterm" ]; then bin="$HOME/.local/bin/magterm"; fi
if [ -z "$bin" ] && [ -x /Applications/Magterm.app/Contents/MacOS/magterm ]; then bin=/Applications/Magterm.app/Contents/MacOS/magterm; fi
actual=""
if [ -n "$bin" ]; then actual=$("$bin" --version) || fail "已发现的执行器无法运行；未尝试替代执行方式"; fi
if [ "$actual" != "$version" ]; then
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT HUP INT TERM
  asset="magterm-$os-$arch.tar.gz"
  ` + delivery + `
  printf '%s\n' "$release_key" > "$tmp/release.pub"
  openssl dgst -sha256 -verify "$tmp/release.pub" -signature "$tmp/SHA256SUMS.sig" "$tmp/SHA256SUMS.txt" >/dev/null
  [ "$(head -n 1 "$tmp/SHA256SUMS.txt")" = "# magterm release v$version" ] || { echo "Signed release version mismatch" >&2; exit 1; }
  expected=$(awk -v a="$asset" '$2==a || $2=="*"a {print $1}' "$tmp/SHA256SUMS.txt")
  [ "${#expected}" -eq 64 ] || { echo "Missing release checksum" >&2; exit 1; }
  if command -v sha256sum >/dev/null 2>&1; then actual=$(sha256sum "$tmp/$asset" | awk '{print $1}'); else actual=$(shasum -a 256 "$tmp/$asset" | awk '{print $1}'); fi
  [ "$actual" = "$expected" ] || { echo "Release checksum mismatch" >&2; exit 1; }
  tar -xzf "$tmp/$asset" -C "$tmp" "magterm-$os-$arch/magterm"
  [ "$("$tmp/magterm-$os-$arch/magterm" --version)" = "$version" ] || exit 1
  mkdir -p "$HOME/.local/bin"
  install -m 700 "$tmp/magterm-$os-$arch/magterm" "$HOME/.local/bin/magterm"
  bin="$HOME/.local/bin/magterm"
fi
"$bin" join --background --hub "$hub" --name "$name" --role "$role" --code "$code"
`
	if v.Temporary() {
		// The private invitation travels inside the stdin script, not argv.
		script = strings.Replace(script, `hub="$2"
name="$3"
role="$4"
release_key="$5"
code="$6"`, `release_key="$2"`, 1)
		// No install or background persistence for temporary assistance. The
		// exact same signed artifact is run from the temporary extraction.
		script = strings.Replace(script, `mkdir -p "$HOME/.local/bin"
  install -m 700 "$tmp/magterm-$os-$arch/magterm" "$HOME/.local/bin/magterm"
  bin="$HOME/.local/bin/magterm"`, `bin="$tmp/magterm-$os-$arch/magterm"`, 1)
		script = strings.Replace(script, `"$bin" join --background --hub "$hub" --name "$name" --role "$role" --code "$code"`, "printf '%s\\n' "+shellWord(EncodeInvitation(hub, v))+" | \"$bin\" join --invite-stdin", 1)
	}
	if v.Temporary() {
		return "sh -s -- " + shellWord(engine.Version) + " " + shellWord(pub) + " <<'MAGTERM_DEVICE_BOOTSTRAP'\n" + script + "\nMAGTERM_DEVICE_BOOTSTRAP\n"
	}
	args := " " + shellWord(engine.Version) + " " + shellWord(hub) + " " + shellWord(v.Name) + " " + shellWord(v.Role) + " " + shellWord(pub) + " " + shellWord(v.Code)
	if artifact != nil {
		// Send large scripts over stdin, never as a single OS argv.
		return "sh -s --" + args + " <<'MAGTERM_DEVICE_BOOTSTRAP'\n" + script + "\nMAGTERM_DEVICE_BOOTSTRAP\n"
	}
	return "sh -c " + shellWord(script) + " magterm-bootstrap" + args
}

func checkLinkHub(hub string) error {
	c := linkClient(4 * time.Second)
	r, e := c.Get(hub + deviceLinkPrefix + "health")
	if e != nil {
		return errors.New("回连入口不可达，请检查网络配置")
	}
	defer r.Body.Close()
	var info map[string]string
	if r.StatusCode != 200 || json.NewDecoder(r.Body).Decode(&info) != nil || info["device_link"] != "1" {
		return errors.New("回连入口未指向 Magterm 受限服务")
	}
	return nil
}

// The personal controller has one default ingress, not a per-device URL.
type deviceIngressStatus struct {
	Address   string `json:"address"`
	Source    string `json:"source"`
	Online    bool   `json:"online"`
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

func (s Server) savedIngress() (string, error) {
	b, e := os.ReadFile(filepath.Join(s.Store.Dir, "device-ingress"))
	if errors.Is(e, os.ErrNotExist) {
		return "", nil
	}
	if e != nil {
		return "", e
	}
	return ValidateLinkHub(strings.TrimSpace(string(b)))
}
func (s Server) resolveIngress(raw string) (string, string, error) {
	if strings.TrimSpace(raw) != "" {
		hub, e := ValidateLinkHub(raw)
		return hub, "override", e
	}
	saved, e := s.savedIngress()
	if e != nil {
		return "", "saved", e
	}
	if saved != "" {
		return saved, "saved", nil
	}
	ts := engine.InspectTailscale(s.ScopedMCPPort)
	if ts.SelfDNSName == "" || ts.BackendState != "Running" {
		return "", "auto", errors.New("未发现可达的回连入口，请先配置本机远程接入")
	}
	hub, e := ValidateLinkHub("https://" + ts.SelfDNSName)
	return hub, "auto", e
}
func (s Server) ingressStatus(raw string) deviceIngressStatus {
	hub, source, e := s.resolveIngress(raw)
	v := deviceIngressStatus{Address: hub, Source: source}
	if e != nil {
		v.Error = e.Error()
		return v
	}
	start := time.Now()
	e = checkLinkHub(hub)
	v.LatencyMS = time.Since(start).Milliseconds()
	if e != nil {
		v.Error = e.Error()
	} else {
		v.Online = true
	}
	return v
}
func (s Server) inviteHub(raw string) (string, error) {
	v := s.ingressStatus(raw)
	if !v.Online {
		return "", errors.New(v.Error)
	}
	return v.Address, nil
}
func (s Server) saveIngress(raw string) error {
	file := filepath.Join(s.Store.Dir, "device-ingress")
	if strings.TrimSpace(raw) == "" {
		e := os.Remove(file)
		if errors.Is(e, os.ErrNotExist) {
			return nil
		}
		return e
	}
	hub, e := ValidateLinkHub(raw)
	if e != nil {
		return e
	}
	// Save a verified address; never retain passwords or URL query tokens.
	if e = checkLinkHub(hub); e != nil {
		return e
	}
	f, e := os.CreateTemp(s.Store.Dir, ".device-ingress-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = io.WriteString(f, hub+"\n")
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), file)
}

type deviceSetupInput struct {
	engine.NodeCreate
	Role      string `json:"role"`
	Password  string `json:"password,omitempty"`
	Hub       string `json:"hub,omitempty"`
	Transport string `json:"transport,omitempty"`
}

func sshSetupArgs(v engine.NodeCreate, password bool) ([]string, error) {
	target := strings.TrimSpace(v.SSHTarget)
	if target == "" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, " \t\r\n\x00") {
		return nil, errors.New("SSH 地址无效")
	}
	if v.SSHPort < 0 || v.SSHPort > 65535 {
		return nil, errors.New("SSH 端口无效")
	}
	args := []string{"-T", "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=8", "-o", "ControlMaster=no", "-o", "ControlPath=none"}
	if password {
		args = append(args, "-o", "BatchMode=no", "-o", "PreferredAuthentications=password,keyboard-interactive", "-o", "NumberOfPasswordPrompts=1")
	} else {
		args = append(args, "-o", "BatchMode=yes")
	}
	if v.SSHConfig != "" {
		args = append(args, "-F", v.SSHConfig, "-o", "UserKnownHostsFile="+filepath.Join(filepath.Dir(v.SSHConfig), "known_hosts"))
	}
	if v.SSHIdentity != "" && !password {
		args = append(args, "-i", v.SSHIdentity, "-o", "IdentitiesOnly=yes")
	}
	if v.SSHPort > 0 {
		args = append(args, "-p", strconv.Itoa(v.SSHPort))
	}
	return append(args, "--", target, "sh -s"), nil
}

// Password is transient and only passed to the OpenSSH askpass subprocess;
// it is never a CLI argument, stored node property, or returned log.
func runSSHSetup(ctx context.Context, v engine.NodeCreate, password, script string) error {
	_, e := runSSHSetupOutput(ctx, v, password, script, false)
	return e
}
func runSSHSetupOutput(ctx context.Context, v engine.NodeCreate, password, script string, strict bool, onLine ...func(string)) (string, error) {
	args, e := sshSetupArgs(v, password != "")
	if e != nil {
		return "", e
	}
	if strict {
		args = append([]string{"-o", "StrictHostKeyChecking=yes"}, args...)
	}
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin = strings.NewReader(script + "\n")
	if password != "" {
		d, e := os.MkdirTemp("", "magterm-askpass-")
		if e != nil {
			return "", e
		}
		defer os.RemoveAll(d)
		helper := filepath.Join(d, "askpass")
		if e = os.WriteFile(helper, []byte("#!/bin/sh\nprintf '%s\\n' \"$MAGTERM_SETUP_PASSWORD\"\n"), 0700); e != nil {
			return "", e
		}
		for _, v := range os.Environ() {
			if !strings.HasPrefix(v, "SSH_ASKPASS=") && !strings.HasPrefix(v, "SSH_ASKPASS_REQUIRE=") && !strings.HasPrefix(v, "DISPLAY=") && !strings.HasPrefix(v, "MAGTERM_SETUP_PASSWORD=") {
				cmd.Env = append(cmd.Env, v)
			}
		}
		cmd.Env = append(cmd.Env, "SSH_ASKPASS="+helper, "SSH_ASKPASS_REQUIRE=force", "DISPLAY=magterm", "MAGTERM_SETUP_PASSWORD="+password)
	}
	// Legacy setup never captures remote enrollment output. Strict relay setup
	// consumes only the explicit result marker.
	if !strict && len(onLine) == 0 {
		if e = cmd.Run(); e != nil {
			return "", errors.New("SSH 连接或远端安装失败；请检查认证、远端网络和发行制品")
		}
		return "", nil
	}
	pipe, e := cmd.StdoutPipe()
	if e != nil {
		return "", e
	}
	if e = cmd.Start(); e != nil {
		return "", errors.New("SSH 启动失败")
	}
	var out strings.Builder
	scan := bufio.NewScanner(pipe)
	scan.Buffer(make([]byte, 4096), 65536)
	for scan.Scan() {
		line := scan.Text()
		if out.Len()+len(line) < 65536 {
			out.WriteString(line)
			out.WriteByte('\n')
		}
		for _, fn := range onLine {
			if fn != nil {
				fn(line)
			}
		}
	}
	if scan.Err() != nil {
		_ = cmd.Process.Kill()
	}
	e = cmd.Wait()
	if e != nil || scan.Err() != nil {
		return strings.TrimSuffix(out.String(), "\n"), errors.New("SSH 连接或远端安装失败；请检查认证、远端网络和发行制品")
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// Enroll a key only when password authentication is necessary for a durable
// SSH connection. Never retain the password.
func (s Server) enrollSSHKey(ctx context.Context, v *deviceSetupInput) error {
	if v.Password == "" {
		return nil
	}
	dir, e := os.MkdirTemp(s.Store.Dir, "ssh-device-")
	if e != nil {
		return e
	}
	key := filepath.Join(dir, "id_ed25519")
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	if e = exec.CommandContext(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "magterm-"+v.Name, "-f", key).Run(); e != nil {
		return e
	}
	pub, e := os.ReadFile(key + ".pub")
	if e != nil {
		return e
	}
	script := `set -eu; umask 077; mkdir -p "$HOME/.ssh"; touch "$HOME/.ssh/authorized_keys"; chmod 600 "$HOME/.ssh/authorized_keys"; key=` + shellWord(strings.TrimSpace(string(pub))) + `; grep -Fqx -- "$key" "$HOME/.ssh/authorized_keys" || printf '%s\n' "$key" >> "$HOME/.ssh/authorized_keys"`
	if e = runSSHSetup(ctx, v.NodeCreate, v.Password, script); e != nil {
		return e
	}
	v.SSHIdentity = key
	v.Password = ""
	ok = true
	return nil
}
func (s Server) setupReverseBridge(ctx context.Context, v *deviceSetupInput) (string, error) {
	port := s.ScopedMCPPort
	if port <= 0 {
		port = engine.DefaultScopedMCPPort
	}
	if e := checkLinkHub(fmt.Sprintf("http://127.0.0.1:%d", port)); e != nil {
		return "", errors.New("本机受限回连入口未启动，无法建立 SSH 回连桥")
	}
	generated := v.Password != ""
	if e := s.enrollSSHKey(ctx, v); e != nil {
		return "", e
	}
	saved := false
	defer func() {
		if generated && !saved {
			s.Store.RemoveGeneratedSSHIdentity(v.SSHIdentity)
		}
	}()
	for range 3 {
		var b [2]byte
		if _, e := rand.Read(b[:]); e != nil {
			return "", e
		}
		rport := 49152 + int(binary.BigEndian.Uint16(b[:])%16384)
		link := engine.ReverseSSHLink{Name: v.Name, Target: v.SSHTarget, SSHPort: v.SSHPort, Identity: v.SSHIdentity, Config: v.SSHConfig, ScopedPort: port, RemotePort: rport}
		if e := s.Store.SSH.EnsureReverse(link); e != nil {
			return "", e
		}
		hub := fmt.Sprintf("http://127.0.0.1:%d", rport)
		check := "for i in 1 2 3 4 5; do curl -fsS --max-time 2 " + shellWord(hub+deviceLinkPrefix+"health") + " >/dev/null && exit 0; sleep 1; done; exit 1"
		if e := runSSHSetup(ctx, v.NodeCreate, "", check); e == nil {
			if e = s.Store.SaveReverseSSHLink(link); e != nil {
				s.Store.SSH.Stop(v.Name)
				return "", e
			}
			saved = true
			return hub, nil
		}
		s.Store.SSH.Stop(v.Name)
	}
	return "", errors.New("SSH 回连桥建立失败：远端 SSH 服务可能禁止反向端口转发")
}

func (s Server) setupDevice(ctx context.Context, p engine.Principal, v deviceSetupInput) (any, error) {
	if !p.Admin {
		return nil, engine.ErrDenied
	}
	if !engine.ValidDeviceRoute("device/"+v.Name) || v.Name == "local-admin" || v.Name == engine.InternalSSHWorkspace {
		return nil, errors.New("无效设备标识")
	}
	if _, e := sshSetupArgs(v.NodeCreate, v.Password != ""); e != nil {
		return nil, e
	}
	if _, e := s.Store.Node(v.Name); e == nil {
		return nil, errors.New("设备标识已存在")
	}
	if v.Transport == "relay" {
		return nil, errors.New("公网中继不能发起 SSH，请使用邀请回连")
	}
	if v.Transport != "" && v.Transport != "direct" {
		return nil, errors.New("无效连接路径")
	}
	if v.Role == "gateway" {
		ctx, cancel := context.WithTimeout(ctx, 155*time.Second)
		defer cancel()
		if addr := s.relayAddress(); v.Transport != "direct" && addr != "" && strings.TrimSpace(v.Hub) == "" {
			inv, bundle, e := s.makeRelayInvite(ctx, p, v.Name, v.Label, v.Role, addr)
			if e != nil {
				return nil, e
			}
			if e = s.bootstrapSSHDevice(ctx, v.NodeCreate, v.Password, bundle, inv); e != nil {
				_, _ = s.Store.CancelPendingInvite(p, inv.Name, inv.Code)
				return nil, e
			}
			// Do not report online before the pinned handshake actually registered it.
			until := time.Now().Add(12 * time.Second)
			for time.Now().Before(until) && ctx.Err() == nil {
				if n, e := s.Store.Node(inv.Name); e == nil {
					return s.Store.ProbeOneNode(ctx, n), nil
				}
				time.Sleep(200 * time.Millisecond)
			}
			return map[string]any{"name": inv.Name, "label": inv.Label, "state": "waiting", "online": false}, nil
		}
		hub, e := s.inviteHub(v.Hub)
		if e == nil {
			e = runSSHSetup(ctx, v.NodeCreate, v.Password, "curl -fsS --max-time 5 "+shellWord(hub+deviceLinkPrefix+"health")+" >/dev/null")
		}
		reverse := false
		if e != nil {
			if strings.TrimSpace(v.Hub) != "" {
				return nil, e
			}
			hub, e = s.setupReverseBridge(ctx, &v)
			if e != nil {
				return nil, e
			}
			reverse = true
		}
		claimed := false
		defer func() {
			if reverse && !claimed {
				if n, e := s.Store.Node(v.Name); e != nil || n.Mode != "callback_gateway" {
					s.Store.RemoveReverseSSHLink(v.Name)
				}
			}
		}()
		inv, e := s.Store.CreateDeviceInvite(p, v.Name, v.Label, "gateway")
		if e != nil {
			return nil, e
		}
		if e = s.bootstrapSSHDevice(ctx, v.NodeCreate, v.Password, hub, inv); e != nil {
			_, _ = s.Store.CancelPendingInvite(p, inv.Name, inv.Code)
			return nil, e
		}
		n, e := s.Store.Node(inv.Name)
		if e != nil {
			return nil, errors.New("远端命令已执行，但尚未完成回连登记")
		}
		claimed = true
		return s.Store.ProbeOneNode(ctx, n), nil
	}
	if v.Role != "terminal" {
		return nil, errors.New("无效设备类型")
	}
	if v.Mode != "ssh" && v.Mode != "reliable_ssh" {
		v.Mode = "reliable_ssh"
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	generated := v.Password != ""
	if e := s.enrollSSHKey(ctx, &v); e != nil {
		return nil, e
	}
	n, e := s.Store.AddNode(p, v.NodeCreate)
	if e != nil {
		if generated {
			s.Store.RemoveGeneratedSSHIdentity(v.SSHIdentity)
		}
		return nil, e
	}
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return s.Store.ProbeOneNode(c, n), nil
}

func (s Server) registerDeviceSetup(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/device-ingress", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		write(w, 200, s.ingressStatus(""))
	}))
	mux.HandleFunc("PUT /api/v1/device-ingress", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var v struct {
			Address string `json:"address"`
		}
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		if e := s.saveIngress(v.Address); e != nil {
			fail(w, e)
			return
		}
		write(w, 200, s.ingressStatus(""))
	}))

	mux.HandleFunc("POST /api/v1/device-setup", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var v deviceSetupInput
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		result, e := s.setupDevice(r.Context(), p, v)
		respond(w, result, e)
	}))
	mux.HandleFunc("POST /api/v1/nodes/{name}/device-setup", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		rem, e := s.childGateway(p, r.PathValue("name"))
		if e != nil {
			fail(w, e)
			return
		}
		var v deviceSetupInput
		if e = decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		if v.Role != "terminal" {
			fail(w, engine.ErrDenied)
			return
		}
		if v.Password != "" {
			n, e := s.Store.Node(r.PathValue("name"))
			if e != nil {
				fail(w, e)
				return
			}
			u, _ := url.Parse(rem.Base)
			if !n.IsCallback() && n.Mode != "ssh_tunnel" && u.Scheme != "https" {
				ip := net.ParseIP(u.Hostname())
				if u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
					fail(w, errors.New("密码接入需要 HTTPS、SSH 隧道或回连网关"))
					return
				}
			}
		}
		// A native SSH terminal always uses a direct path. Do not send a new
		// transport field to an older owner that already implements native SSH.
		if v.Transport != "" && v.Transport != "direct" {
			fail(w, errors.New("经公网中继只能邀请回连"))
			return
		}
		v.Transport = ""
		// A gateway link may authorize a first-hop terminal, not a nested gateway.
		raw, e := json.Marshal(v)
		if e != nil {
			fail(w, e)
			return
		}
		data, e := rem.Request(r.Context(), "POST", "/api/v1/device-setup", strings.NewReader(string(raw)))
		if e != nil {
			fail(w, e)
			return
		}
		if n, e := s.Store.Node(r.PathValue("name")); e == nil {
			refreshGatewayDirectory(r.Context(), s.Store, n)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}))
}

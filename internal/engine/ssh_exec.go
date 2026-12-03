package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
)

const (
	ConnStateIdle         = "idle"
	ConnStateConnecting   = "connecting"
	ConnStateReady        = "ready"
	ConnStateReconnecting = "reconnecting"
	ConnStateOffline      = "offline"
)

type SSHHostCandidate struct {
	Alias        string `json:"alias"`
	HostName     string `json:"hostname"`
	User         string `json:"user,omitempty"`
	Port         int    `json:"port,omitempty"`
	IdentityFile string `json:"identity_file,omitempty"`
	Source       string `json:"source"` // "ssh_config" | "tailscale"
	OS           string `json:"os,omitempty"`
	Online       bool   `json:"online"`
}

func DiscoverSSHConfigHosts(scopedPort int) []SSHHostCandidate {
	home, _ := os.UserHomeDir()
	seen := map[string]bool{}
	var out []SSHHostCandidate

	if home != "" {
		cfgPath := filepath.Join(home, ".ssh", "config")
		for _, c := range parseSSHConfigFile(cfgPath, home, map[string]bool{}) {
			if !seen[c.Alias] {
				seen[c.Alias] = true
				out = append(out, c)
			}
		}
	}

	return out
}

func parseSSHConfigFile(path, home string, visited map[string]bool) []SSHHostCandidate {
	abs, err := filepath.Abs(path)
	if err != nil || visited[abs] {
		return nil
	}
	visited[abs] = true
	f, err := os.Open(abs)
	if err != nil {
		return nil
	}
	defer f.Close()

	var out []SSHHostCandidate
	var curAliases []string
	var curHost, curUser, curIdentity string
	var curPort int

	flush := func() {
		for _, a := range curAliases {
			if a == "" || strings.ContainsAny(a, "*?!") {
				continue
			}
			hn := curHost
			if hn == "" {
				hn = a
			}
			out = append(out, SSHHostCandidate{
				Alias:        a,
				HostName:     hn,
				User:         curUser,
				Port:         curPort,
				IdentityFile: curIdentity,
				Source:       "ssh_config",
				Online:       true,
			})
		}
		curAliases = nil
		curHost, curUser, curIdentity = "", "", ""
		curPort = 0
	}

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.Index(line, " #"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		var key, val string
		if eq := strings.IndexByte(line, '='); eq > 0 && !strings.ContainsAny(line[:eq], " \t") {
			key = strings.ToLower(strings.TrimSpace(line[:eq]))
			val = strings.TrimSpace(line[eq+1:])
		} else {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			key = strings.ToLower(fields[0])
			val = strings.TrimSpace(line[len(fields[0]):])
		}
		val = strings.Trim(val, `"`)
		switch key {
		case "include":
			flush()
			for _, pat := range strings.Fields(val) {
				if strings.HasPrefix(pat, "~/") {
					pat = filepath.Join(home, pat[2:])
				} else if !filepath.IsAbs(pat) {
					pat = filepath.Join(filepath.Dir(abs), pat)
				}
				matches, _ := filepath.Glob(pat)
				for _, m := range matches {
					out = append(out, parseSSHConfigFile(m, home, visited)...)
				}
			}
		case "host":
			flush()
			curAliases = strings.Fields(val)
		case "hostname":
			curHost = val
		case "user":
			curUser = val
		case "port":
			curPort, _ = strconv.Atoi(val)
		case "identityfile":
			curIdentity = val
		}
	}
	flush()
	return out
}

type sshConnEntry struct {
	state      string
	latencyMs  int64
	lastErr    string
	runtime    *RuntimeSummary
	remoteHome string
	updatedAt  time.Time
}

type SSHControlPool struct {
	mu       sync.Mutex
	dir      string
	entries  map[string]*sshConnEntry
	nodes    map[string]Node
	resolver func(string) (Node, bool)

	activeMu   sync.Mutex
	activePIDs map[string]int
}

func (p *SSHControlPool) SetNodeResolver(fn func(string) (Node, bool)) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.resolver = fn
	p.mu.Unlock()
}

func (p *SSHControlPool) resolveNode(name string) (Node, bool) {
	if p == nil || name == "" {
		return Node{}, false
	}
	p.mu.Lock()
	n, ok := p.nodes[name]
	fn := p.resolver
	p.mu.Unlock()
	if ok && n.SSHTarget != "" {
		return n, true
	}
	if fn != nil {
		if resolved, rOK := fn(name); rOK {
			p.mu.Lock()
			p.nodes[name] = resolved
			p.mu.Unlock()
			return resolved, true
		}
	}
	return Node{}, false
}

func encodePowerShellCommand(psScript string) string {
	u16 := utf16.Encode([]rune(psScript))
	b := make([]byte, len(u16)*2)
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(b[i*2:], v)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func NewSSHControlPool(storeDir string) *SSHControlPool {
	sum := sha256.Sum256([]byte(storeDir))
	var cmDir string
	if runtime.GOOS == "windows" {
		cmDir = filepath.Join(os.TempDir(), "mt-cm-"+hex.EncodeToString(sum[:4]))
	} else {
		cmDir = fmt.Sprintf("/tmp/qr-cm-%d-%s", os.Getuid(), hex.EncodeToString(sum[:4]))
	}
	_ = os.MkdirAll(cmDir, 0700)
	_ = os.Chmod(cmDir, 0700)
	return &SSHControlPool{
		dir:        cmDir,
		entries:    make(map[string]*sshConnEntry),
		nodes:      make(map[string]Node),
		activePIDs: make(map[string]int),
	}
}

func (p *SSHControlPool) registerActiveSSH(jobID string, pid int) {
	if p == nil || jobID == "" {
		return
	}
	p.activeMu.Lock()
	if pid <= 0 {
		delete(p.activePIDs, jobID)
	} else {
		p.activePIDs[jobID] = pid
	}
	p.activeMu.Unlock()
}

func (p *SSHControlPool) ActiveTransportPID(jobID string) int {
	if p == nil {
		return 0
	}
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	return p.activePIDs[jobID]
}

func (p *SSHControlPool) controlSocketPath(n Node) string {
	_ = os.MkdirAll(p.dir, 0700)
	key := fmt.Sprintf("%s|%s|%d|%s|%s|%s", n.Name, n.SSHTarget, n.SSHPort, n.SSHIdentity, n.SSHConfig, n.JumpNode())
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(p.dir, hex.EncodeToString(sum[:8])+".s")
}

func quoteSSHProxyWord(s string) string {
	s = strings.ReplaceAll(s, "%", "%%")
	if !strings.ContainsAny(s, " \t\"'\\$&;|<>()") {
		return s
	}
	if runtime.GOOS == "windows" {
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	return shellQuote(s)
}

func (p *SSHControlPool) ProxyCommandForJump(jumpName string) string {
	return p.proxyCommandDepth(jumpName, 1)
}

func (p *SSHControlPool) proxyCommandDepth(jumpName string, depth int) string {
	if p == nil || jumpName == "" || depth > 3 {
		return ""
	}
	jn, ok := p.resolveNode(jumpName)
	if !ok || !jn.IsNativeSSH() || jn.SSHTarget == "" {
		return ""
	}
	sshBin := "ssh"
	if resolved, err := executable("ssh"); err == nil && resolved != "" {
		sshBin = resolved
	}
	jArgs := p.muxArgsDepth(jn, true, depth)
	parts := make([]string, 0, len(jArgs)+5)
	parts = append(parts, quoteSSHProxyWord(sshBin))
	for _, a := range jArgs {
		parts = append(parts, quoteSSHProxyWord(a))
	}
	parts = append(parts, "-W", "%h:%p", "--", quoteSSHProxyWord(jn.SSHTarget))
	return strings.Join(parts, " ")
}

func (p *SSHControlPool) MuxArgs(n Node, quiet bool) []string {
	return p.muxArgsDepth(n, quiet, 0)
}

func (p *SSHControlPool) muxArgsDepth(n Node, quiet bool, depth int) []string {
	if n.Name != "" {
		p.mu.Lock()
		p.nodes[n.Name] = n
		p.mu.Unlock()
	}
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=6",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
	}
	if runtime.GOOS != "windows" {
		sock := p.controlSocketPath(n)
		args = append(args,
			"-o", "ControlMaster=auto",
			"-o", "ControlPath="+sock,
			"-o", "ControlPersist=10m",
		)
	}
	if jump := n.JumpNode(); jump != "" && depth < 3 {
		if pc := p.proxyCommandDepth(jump, depth+1); pc != "" {
			args = append(args, "-o", "ProxyCommand="+pc)
		}
	}
	if n.SSHConfig != "" {
		args = append(args, "-F", n.SSHConfig)
		kh := filepath.Join(filepath.Dir(n.SSHConfig), "known_hosts")
		args = append(args, "-o", "UserKnownHostsFile="+kh)
	}
	if n.SSHIdentity != "" {
		idPath := n.SSHIdentity
		if strings.HasPrefix(idPath, "~/") {
			if h, e := os.UserHomeDir(); e == nil {
				idPath = filepath.Join(h, idPath[2:])
			}
		}
		args = append(args, "-i", idPath, "-o", "IdentitiesOnly=yes")
	}
	if n.SSHPort > 0 && (n.SSHPort != 22 || n.SSHConfig != "" || strings.Contains(n.SSHTarget, "@")) {
		args = append(args, "-p", strconv.Itoa(n.SSHPort))
	}
	if quiet {
		args = append(args, "-q")
	}
	return args
}

func (p *SSHControlPool) CheckMux(n Node) bool {
	if p == nil || n.SSHTarget == "" || runtime.GOOS == "windows" {
		return false
	}
	sock := p.controlSocketPath(n)
	if _, err := os.Stat(sock); err != nil {
		return false
	}
	sshBin, err := executable("ssh")
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	args := append([]string{"-O", "check"}, p.MuxArgs(n, true)...)
	args = append(args, n.SSHTarget)
	cmd := exec.CommandContext(ctx, sshBin, args...)
	cmd.Env = cleanEnv()
	return cmd.Run() == nil
}

func (p *SSHControlPool) DropMux(n Node) {
	if p == nil || n.SSHTarget == "" || runtime.GOOS == "windows" {
		return
	}
	sock := p.controlSocketPath(n)
	if sshBin, err := executable("ssh"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
		args := append([]string{"-O", "exit"}, p.MuxArgs(n, true)...)
		args = append(args, n.SSHTarget)
		cmd := exec.CommandContext(ctx, sshBin, args...)
		cmd.Env = cleanEnv()
		_ = cmd.Run()
		cancel()
	}
	_ = os.Remove(sock)
}

func (p *SSHControlPool) Stop(name string, n *Node) {
	if p == nil {
		return
	}
	if n != nil && n.SSHTarget != "" {
		p.DropMux(*n)
	}
	p.mu.Lock()
	delete(p.entries, name)
	delete(p.nodes, name)
	p.mu.Unlock()
}

func (p *SSHControlPool) CloseAll() {
	if p == nil {
		return
	}
	p.mu.Lock()
	nodeList := make([]Node, 0, len(p.nodes))
	for _, n := range p.nodes {
		nodeList = append(nodeList, n)
	}
	p.nodes = make(map[string]Node)
	p.entries = make(map[string]*sshConnEntry)
	p.mu.Unlock()
	for _, n := range nodeList {
		p.DropMux(n)
	}
	entries, _ := os.ReadDir(p.dir)
	for _, e := range entries {
		_ = os.Remove(filepath.Join(p.dir, e.Name()))
	}
}

func (p *SSHControlPool) Snapshot(name string) (state string, latencyMs int64, rt *RuntimeSummary, remoteHome string, lastErr string) {
	if p == nil {
		return ConnStateIdle, 0, nil, "", ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ent, ok := p.entries[name]
	if !ok {
		return ConnStateIdle, 0, nil, "", ""
	}
	return ent.state, ent.latencyMs, ent.runtime, ent.remoteHome, ent.lastErr
}

func (p *SSHControlPool) setState(name, state, errMsg string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	ent, ok := p.entries[name]
	if !ok {
		ent = &sshConnEntry{}
		p.entries[name] = ent
	}
	ent.state = state
	ent.lastErr = errMsg
	ent.updatedAt = time.Now()
	p.mu.Unlock()
}

func (p *SSHControlPool) EnsureReady(ctx context.Context, n Node) (latencyMs int64, rt *RuntimeSummary, remoteHome string, connState string, err error) {
	if p == nil {
		return 0, nil, "", ConnStateOffline, errors.New("SSH 复用池未初始化")
	}
	sshBin, err := executable("ssh")
	if err != nil {
		p.setState(n.Name, ConnStateOffline, "未找到本机 ssh 客户端")
		return 0, nil, "", ConnStateOffline, errors.New("未找到本机 ssh 客户端")
	}

	wasMuxAlive := p.CheckMux(n)
	prevState, _, cachedRT, cachedHome, _ := p.Snapshot(n.Name)
	if !wasMuxAlive {
		if prevState == ConnStateReady || prevState == ConnStateReconnecting {
			p.setState(n.Name, ConnStateReconnecting, "正在重建 ControlMaster 复用连接")
		} else {
			p.setState(n.Name, ConnStateConnecting, "正在建立 SSH 连接")
		}
	}

	if wasMuxAlive && cachedRT != nil {
		t0 := time.Now()
		args := append([]string{"-n", "-T"}, p.MuxArgs(n, true)...)
		pingCmd := "true"
		if cachedRT.OS == "windows" {
			pingCmd = `powershell -NoLogo -NoProfile -NonInteractive -Command "exit 0"`
		}
		args = append(args, n.SSHTarget, pingCmd)
		cmd := exec.CommandContext(ctx, sshBin, args...)
		setDetachedSysProcAttr(cmd)
		cmd.Env = cleanEnv()
		if runErr := cmd.Run(); runErr == nil {
			rtt := time.Since(t0).Milliseconds()
			p.mu.Lock()
			if ent, ok := p.entries[n.Name]; ok {
				ent.state = ConnStateReady
				ent.latencyMs = rtt
				ent.lastErr = ""
				ent.updatedAt = time.Now()
			}
			p.mu.Unlock()
			return rtt, cachedRT, cachedHome, ConnStateReady, nil
		}
		p.DropMux(n)
		p.setState(n.Name, ConnStateReconnecting, "复用通道失效，正在重连")
		wasMuxAlive = false
	}

	probeCmd := `uname -s; uname -m; (hostname 2>/dev/null || uname -n 2>/dev/null || echo unknown); (sysctl -n hw.ncpu 2>/dev/null || nproc 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || grep -c ^processor /proc/cpuinfo 2>/dev/null || echo 1); printf '%s\n%s\n' "${SHELL:-/bin/sh}" "$HOME"`
	t0 := time.Now()
	args := append([]string{"-n", "-T"}, p.MuxArgs(n, true)...)
	args = append(args, n.SSHTarget, probeCmd)
	cmd := exec.CommandContext(ctx, sshBin, args...)
	setDetachedSysProcAttr(cmd)
	cmd.Env = cleanEnv()
	out, runErr := cmd.Output()
	rtt := time.Since(t0).Milliseconds()

	parseLines := func(raw []byte) []string {
		s := strings.ReplaceAll(string(raw), "\r\n", "\n")
		return strings.Split(strings.TrimSpace(s), "\n")
	}
	lines := parseLines(out)
	firstLower := ""
	if len(lines) > 0 {
		firstLower = strings.ToLower(strings.TrimSpace(lines[0]))
	}
	looksWindows := strings.Contains(firstLower, "windows") || strings.Contains(firstLower, "mingw") || strings.Contains(firstLower, "msys") || strings.Contains(firstLower, "cygwin")

	if runErr != nil || looksWindows {
		psProbe := `[Console]::OutputEncoding=[Text.Encoding]::UTF8; Write-Output 'windows'; Write-Output $env:PROCESSOR_ARCHITECTURE; Write-Output $env:COMPUTERNAME; Write-Output $env:NUMBER_OF_PROCESSORS; Write-Output 'powershell.exe'; Write-Output $HOME`
		tWin := time.Now()
		winArgs := append([]string{"-n", "-T"}, p.MuxArgs(n, true)...)
		winArgs = append(winArgs, n.SSHTarget, "powershell -NoLogo -NoProfile -NonInteractive -EncodedCommand "+encodePowerShellCommand(psProbe))
		winCmd := exec.CommandContext(ctx, sshBin, winArgs...)
		setDetachedSysProcAttr(winCmd)
		winCmd.Env = cleanEnv()
		if winOut, winErr := winCmd.Output(); winErr == nil {
			wLines := parseLines(winOut)
			if len(wLines) > 0 && strings.EqualFold(strings.TrimSpace(wLines[0]), "windows") {
				lines = wLines
				runErr = nil
				rtt = time.Since(tWin).Milliseconds()
			}
		}
	}

	if runErr != nil {
		msg := "SSH 连接不可达（请确认目标在线且免密公钥可用）"
		p.setState(n.Name, ConnStateOffline, msg)
		return 0, nil, "", ConnStateOffline, errors.New(msg)
	}

	getLine := func(i int, def string) string {
		if i < len(lines) && strings.TrimSpace(lines[i]) != "" {
			return strings.TrimSpace(lines[i])
		}
		return def
	}
	osName := strings.ToLower(getLine(0, "unix"))
	if strings.Contains(osName, "windows") || strings.Contains(osName, "mingw") || strings.Contains(osName, "msys") {
		osName = "windows"
	}

	if !wasMuxAlive && p.CheckMux(n) {
		tWarm := time.Now()
		wArgs := append([]string{"-n", "-T"}, p.MuxArgs(n, true)...)
		pingCmd := "true"
		if osName == "windows" {
			pingCmd = `powershell -NoLogo -NoProfile -NonInteractive -Command "exit 0"`
		}
		wArgs = append(wArgs, n.SSHTarget, pingCmd)
		wCmd := exec.CommandContext(ctx, sshBin, wArgs...)
		setDetachedSysProcAttr(wCmd)
		wCmd.Env = cleanEnv()
		if wCmd.Run() == nil {
			rtt = time.Since(tWarm).Milliseconds()
		}
	}
	arch := strings.ToLower(getLine(1, "unknown"))
	if arch == "aarch64" {
		arch = "arm64"
	} else if arch == "x86_64" {
		arch = "amd64"
	}
	host := getLine(2, n.Name)
	cpus, _ := strconv.Atoi(getLine(3, "1"))
	if cpus <= 0 {
		cpus = 1
	}
	sh := getLine(4, "/bin/sh")
	rHome := getLine(5, "~")

	summary := &RuntimeSummary{
		Hostname:  host,
		OS:        osName,
		Arch:      arch,
		CPUs:      cpus,
		Shell:     sh,
		Version:   "native-ssh",
		MaxActive: MaxActive,
	}

	p.mu.Lock()
	p.entries[n.Name] = &sshConnEntry{
		state:      ConnStateReady,
		latencyMs:  rtt,
		runtime:    summary,
		remoteHome: rHome,
		updatedAt:  time.Now(),
	}
	p.mu.Unlock()
	return rtt, summary, rHome, ConnStateReady, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func expandRemotePathExpr(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "~" {
		return `"$HOME"`
	}
	if strings.HasPrefix(p, "~/") {
		return `"$HOME/"` + shellQuote(p[2:])
	}
	return shellQuote(p)
}

func buildRemoteCdSnippet(defaultCwd, reqCwd string) string {
	base := strings.TrimSpace(defaultCwd)
	if base == "" {
		base = "~"
	}
	req := strings.TrimSpace(reqCwd)
	if req == "" || req == "." {
		return "cd " + expandRemotePathExpr(base)
	}
	if strings.HasPrefix(req, "/") || req == "~" || strings.HasPrefix(req, "~/") {
		return "cd " + expandRemotePathExpr(req)
	}
	return "cd " + expandRemotePathExpr(base) + " && cd " + shellQuote(req)
}

func buildRemoteEnvExports(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString("export ")
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(shellQuote(env[k]))
		b.WriteByte('\n')
	}
	return b.String()
}

func buildRemoteExecExpr(spec Spec) string {
	if spec.Command != "" {
		return `exec "${SHELL:-/bin/sh}" -lc ` + shellQuote(spec.Command)
	}
	quoted := make([]string, 0, len(spec.Argv))
	for _, a := range spec.Argv {
		quoted = append(quoted, shellQuote(a))
	}
	return "exec " + strings.Join(quoted, " ")
}

func buildRemotePersistentPTYScript(id string, defaultCwd string, spec Spec) string {
	rcDir := "/tmp/qr-rc-" + id[:16]
	var b strings.Builder
	b.WriteString("export TERM=xterm-256color COLORTERM=truecolor SHELL_SESSIONS_DISABLE=1\n")
	b.WriteString(buildRemoteEnvExports(spec.Env))
	b.WriteString(buildRemoteCdSnippet(defaultCwd, spec.Cwd) + " || exit 126\n")
	if spec.Command != "" && !spec.Persistent {
		b.WriteString(`exec "${SHELL:-/bin/sh}" -lc ` + shellQuote(spec.Command) + "\n")
		return b.String()
	}
	if len(spec.Argv) > 0 && !spec.Persistent {
		b.WriteString(buildRemoteExecExpr(spec) + "\n")
		return b.String()
	}
	b.WriteString("rc=" + shellQuote(rcDir) + "\n")
	b.WriteString("mkdir -p \"$rc\" && chmod 700 \"$rc\"\n")
	b.WriteString("trap 'rm -rf \"$rc\"' EXIT HUP INT TERM\n")
	b.WriteString(`sh_bin="${SHELL:-/bin/sh}"
sh_name=$(basename "$sh_bin")
if [ "$sh_name" = "zsh" ]; then
  printf '%s\n' '[[ -f "$HOME/.zshenv" ]] && source "$HOME/.zshenv"' > "$rc/.zshenv"
  printf '%s\n' '[[ -f "$HOME/.zprofile" ]] && source "$HOME/.zprofile"' > "$rc/.zprofile"
  cat > "$rc/.zshrc" <<'__MT_EOF__'
export ZDOTDIR="$HOME"
unsetopt PROMPT_SP 2>/dev/null || true
[[ -f "$HOME/.zshrc" ]] && source "$HOME/.zshrc"
unsetopt PROMPT_SP 2>/dev/null || true
__mt_precmd() {
  local ec=$?
  printf '\033]133;D;%d;%s\007' "$ec" "$PWD"
}
typeset -ga precmd_functions
if (( ! ${precmd_functions[(I)__mt_precmd]} )); then
  precmd_functions+=(__mt_precmd)
fi
__MT_EOF__
  ZDOTDIR="$rc" "$sh_bin" -il
elif [ "$sh_name" = "bash" ]; then
  cat > "$rc/bashrc" <<'__MT_EOF__'
[[ -f /etc/profile ]] && source /etc/profile
if [[ -f "$HOME/.bash_profile" ]]; then
  source "$HOME/.bash_profile"
elif [[ -f "$HOME/.bashrc" ]]; then
  source "$HOME/.bashrc"
fi
__mt_pc() {
  local ec=$?
  printf '\033]133;D;%d;%s\007' "$ec" "$PWD"
}
PROMPT_COMMAND="__mt_pc${PROMPT_COMMAND:+;$PROMPT_COMMAND}"
__MT_EOF__
  "$sh_bin" --rcfile "$rc/bashrc" -i
else
  PS1='$ ' "$sh_bin" -i
fi
`)
	return b.String()
}

func buildRemoteWindowsPowerShellScript(defaultCwd string, spec Spec, persistent, ptyMode bool) string {
	var b strings.Builder
	b.WriteString("[Console]::InputEncoding = [System.Text.Encoding]::UTF8; [Console]::OutputEncoding = [System.Text.Encoding]::UTF8; $OutputEncoding = [System.Text.Encoding]::UTF8\n")
	if len(spec.Env) > 0 {
		keys := make([]string, 0, len(spec.Env))
		for k := range spec.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			b.WriteString("$env:" + k + " = " + psSingleQuote(spec.Env[k]) + "\n")
		}
	}
	cwd := strings.TrimSpace(spec.Cwd)
	if cwd == "" || cwd == "." {
		cwd = strings.TrimSpace(defaultCwd)
	}
	if cwd != "" && cwd != "~" {
		if strings.HasPrefix(cwd, "~/") || strings.HasPrefix(cwd, "~\\") {
			b.WriteString("Set-Location -LiteralPath (Join-Path $HOME " + psSingleQuote(cwd[2:]) + ") -ErrorAction Stop\n")
		} else {
			b.WriteString("Set-Location -LiteralPath " + psSingleQuote(cwd) + " -ErrorAction Stop\n")
		}
	}
	if persistent {
		if ptyMode {
			b.WriteString(`function global:prompt { $ec = if ($?) { 0 } else { 1 }; "$([char]27)]133;D;$ec;$($executionContext.SessionState.Path.CurrentLocation.Path)$([char]7)PS $($executionContext.SessionState.Path.CurrentLocation)> " }` + "\n")
		} else {
			b.WriteString("& powershell -NoLogo -NoProfile -NoExit -Command -\n")
		}
		return b.String()
	}
	if spec.Command != "" {
		b.WriteString("$global:LASTEXITCODE = 0\n")
		b.WriteString("& ([ScriptBlock]::Create(" + psSingleQuote(spec.Command) + "))\n")
		b.WriteString("if ($LASTEXITCODE -ne $null -and $LASTEXITCODE -ne 0) { exit $LASTEXITCODE } elseif (-not $?) { exit 1 } else { exit 0 }\n")
		return b.String()
	}
	if len(spec.Argv) > 0 {
		quoted := make([]string, 0, len(spec.Argv))
		for _, a := range spec.Argv {
			quoted = append(quoted, psSingleQuote(a))
		}
		b.WriteString("& " + strings.Join(quoted, " ") + "\n")
		b.WriteString("if ($LASTEXITCODE -ne $null) { exit $LASTEXITCODE } elseif (-not $?) { exit 1 } else { exit 0 }\n")
	}
	return b.String()
}

func (s *Store) workerSSH(id string, j Job, n Node, initStdin []byte, f *os.File, fw *framedWriter, sockLn net.Listener, wrapCtrl func(http.Handler) http.Handler, ws *workerEventState) error {
	sshBin, err := executable("ssh")
	if err != nil {
		return s.finish(id, "failed", nil, "", "未找到本机 ssh 客户端", false)
	}
	onPromptMark := func(exitCode int, cwd string) {
		now := time.Now().UnixMilli()
		if cwd != "" {
			_, _ = s.DB.Exec("UPDATE jobs SET last_exit=?,cwd=?,cmd_seq=cmd_seq+1,updated=? WHERE id=?", exitCode, cwd, now, id)
		} else {
			_, _ = s.DB.Exec("UPDATE jobs SET last_exit=?,cmd_seq=cmd_seq+1,updated=? WHERE id=?", exitCode, now, id)
		}
		ws.cmdSeq.Add(1)
		ws.broker.Publish(id)
	}

	var rt *RuntimeSummary
	if s.Mux != nil {
		_, _, rt, _, _ = s.Mux.Snapshot(n.Name)
		if rt == nil {
			pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, rt, _, _, _ = s.Mux.EnsureReady(pctx, n)
			cancel()
		}
	}

	if j.Mode == "pty" {
		return s.workerSSHPTY(id, j, n, rt, sshBin, initStdin, f, fw, sockLn, wrapCtrl, ws, onPromptMark)
	}
	if rt != nil && rt.OS == "windows" {
		return s.workerWindowsSSHPipe(id, j, n, sshBin, initStdin, f, fw, sockLn, wrapCtrl, ws, onPromptMark)
	}
	if n.Mode == "reliable_ssh" {
		return s.workerReliableSSH(id, j, n, sshBin, initStdin, f, fw, sockLn, wrapCtrl, ws, onPromptMark)
	}
	return s.workerNativeSSHPipe(id, j, n, sshBin, initStdin, f, fw, sockLn, wrapCtrl, ws, onPromptMark)
}

func (s *Store) workerSSHPTY(id string, j Job, n Node, rt *RuntimeSummary, sshBin string, initStdin []byte, f *os.File, fw *framedWriter, sockLn net.Listener, wrapCtrl func(http.Handler) http.Handler, ws *workerEventState, onPromptMark func(int, string)) error {
	args := append([]string{"-tt"}, s.Mux.MuxArgs(n, true)...)
	if rt != nil && rt.OS == "windows" {
		psScript := buildRemoteWindowsPowerShellScript(n.DefaultCwd, j.Spec, j.Persistent, true)
		if j.Persistent {
			args = append(args, n.SSHTarget, "powershell -NoLogo -NoExit -EncodedCommand "+encodePowerShellCommand(psScript))
		} else {
			args = append(args, n.SSHTarget, "powershell -NoLogo -NoProfile -EncodedCommand "+encodePowerShellCommand(psScript))
		}
	} else {
		script := buildRemotePersistentPTYScript(id, n.DefaultCwd, j.Spec)
		args = append(args, n.SSHTarget, "sh -c "+shellQuote(script))
	}

	ptySess, dispatched, err := startSSHPTY(j.Spec.Cols, j.Spec.Rows, sshBin, args, cleanEnv(), func() (bool, error) {
		return s.markDispatched(id)
	})
	if err != nil {
		if dispatched {
			s.Mux.setState(n.Name, ConnStateOffline, err.Error())
			return s.finishBeforeStart(id, "failed", "启动远端 SSH PTY 失败："+err.Error())
		}
		return s.finish(id, "failed", nil, "", err.Error(), false)
	}
	if ptySess == nil {
		return s.finish(id, "cancelled", nil, "", "执行前已取消", false)
	}
	defer ptySess.Close()

	procPID := ptySess.PID()
	s.Mux.registerActiveSSH(id, procPID)
	defer s.Mux.registerActiveSSH(id, 0)

	initCwd := j.Spec.Cwd
	if initCwd == "" || initCwd == "." {
		initCwd = n.DefaultCwd
	}
	res, err := s.DB.Exec(
		"UPDATE jobs SET state='running',pid=?,cwd=?,updated=? WHERE id=? AND state='starting' AND cancel_requested=0",
		procPID, initCwd, time.Now().UnixMilli(), id,
	)
	if err != nil {
		_ = ptySess.Signal("SIGKILL", false)
		return err
	}
	if nr, _ := res.RowsAffected(); nr != 1 {
		_ = ptySess.Signal("SIGKILL", false)
		_, _, _ = ptySess.Wait()
		return s.finish(id, "cancelled", nil, "", "启动后收到取消", false)
	}
	s.Mux.setState(n.Name, ConnStateReady, "")

	var stdinMu sync.Mutex
	userStopped := atomic.Bool{}

	if sockLn != nil {
		mux := http.NewServeMux()
		ws.registerWaitHandler(mux, id)
		mux.HandleFunc("POST /write", func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
			closeEOF := r.URL.Query().Get("eof") == "1"
			stdinMu.Lock()
			defer stdinMu.Unlock()
			var wErr error
			if len(data) > 0 {
				_, wErr = ptySess.Write(data)
			}
			if closeEOF && wErr == nil {
				_, wErr = ptySess.Write([]byte{0x04})
			}
			if wErr != nil {
				http.Error(w, wErr.Error(), 400)
				return
			}
			w.WriteHeader(200)
		})
		mux.HandleFunc("POST /signal", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Signal string `json:"signal"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			sigUpper := strings.ToUpper(strings.TrimSpace(req.Signal))
			stdinMu.Lock()
			switch sigUpper {
			case "EOF":
				_, _ = ptySess.Write([]byte{0x04})
				stdinMu.Unlock()
				w.WriteHeader(200)
				return
			case "INT", "SIGINT":
				_, _ = ptySess.Write([]byte{0x03})
				stdinMu.Unlock()
				w.WriteHeader(200)
				return
			case "TSTP", "SIGTSTP":
				_, _ = ptySess.Write([]byte{0x1a})
				stdinMu.Unlock()
				w.WriteHeader(200)
				return
			}
			stdinMu.Unlock()
			if _, ok := normalizeSignalName(sigUpper); !ok {
				http.Error(w, "不支持的信号："+req.Signal, 400)
				return
			}
			userStopped.Store(true)
			_ = ptySess.Signal(sigUpper, false)
			w.WriteHeader(200)
		})
		mux.HandleFunc("POST /resize", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Cols uint16 `json:"cols"`
				Rows uint16 `json:"rows"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			req.Cols = min(max(req.Cols, 20), 500)
			req.Rows = min(max(req.Rows, 5), 250)
			if e := ptySess.Resize(req.Cols, req.Rows); e != nil {
				http.Error(w, e.Error(), 400)
				return
			}
			_, _ = s.DB.Exec("UPDATE jobs SET cols=?,rows=?,updated=? WHERE id=?", int(req.Cols), int(req.Rows), time.Now().UnixMilli(), id)
			w.WriteHeader(200)
		})
		ctrlSrv := &http.Server{Handler: wrapCtrl(mux), ReadHeaderTimeout: 3 * time.Second}
		go func() { _ = ctrlSrv.Serve(sockLn) }()
		defer ctrlSrv.Close()
	}

	if len(initStdin) > 0 {
		go func() {
			stdinMu.Lock()
			defer stdinMu.Unlock()
			_, _ = ptySess.Write(initStdin)
			if j.Spec.StdinEOF {
				_, _ = ptySess.Write([]byte{0x04})
			}
		}()
	}

	var (
		ioWG    sync.WaitGroup
		ptyCode *int
		ptySig  string
	)
	ioWG.Add(1)
	go func() {
		defer ioWG.Done()
		var dst io.Writer = fw.streamAdapter(StreamPTY)
		if j.Persistent {
			dst = &osc133Filter{dst: dst, onMark: onPromptMark}
		}
		buf := make([]byte, 32768)
		for {
			nr, rErr := ptySess.Read(buf)
			if nr > 0 {
				_, _ = dst.Write(buf[:nr])
			}
			if rErr != nil {
				break
			}
		}
	}()

	done := make(chan error, 1)
	go func() {
		var wErr error
		ptyCode, ptySig, wErr = ptySess.Wait()
		if ptyCode != nil && *ptyCode == 255 && !userStopped.Load() {
			s.Mux.DropMux(n)
			s.Mux.setState(n.Name, ConnStateOffline, "SSH PTY 中断，原会话结果未知；不会自动重建或重放输入")
		}
		_ = ptySess.Close()
		ioWG.Wait()
		done <- wErr
	}()

	return s.superviseLoop(id, j, func() int { return procPID }, done, func() (*int, string) {
		return ptyCode, ptySig
	}, f, fw, &userStopped)
}

func (s *Store) workerWindowsSSHPipe(id string, j Job, n Node, sshBin string, initStdin []byte, f *os.File, fw *framedWriter, sockLn net.Listener, wrapCtrl func(http.Handler) http.Handler, ws *workerEventState, onPromptMark func(int, string)) error {
	psScript := buildRemoteWindowsPowerShellScript(n.DefaultCwd, j.Spec, j.Persistent, false)
	needStdin := j.Mode == "stream" || j.Persistent || len(initStdin) > 0
	args := []string{"-T"}
	if !needStdin {
		args = append(args, "-n")
	}
	args = append(args, s.Mux.MuxArgs(n, true)...)
	args = append(args, n.SSHTarget, "powershell -NoLogo -NoProfile -EncodedCommand "+encodePowerShellCommand(psScript))

	cmd := exec.Command(sshBin, args...)
	cmd.Env = cleanEnv()
	setPgidSysProcAttr(cmd)
	stdoutPipe, e1 := cmd.StdoutPipe()
	stderrPipe, e2 := cmd.StderrPipe()
	if e1 != nil || e2 != nil {
		return s.finish(id, "failed", nil, "", "创建 SSH 输出管道失败", false)
	}
	var stdinWriter io.WriteCloser
	if needStdin {
		var sErr error
		stdinWriter, sErr = cmd.StdinPipe()
		if sErr != nil {
			return s.finish(id, "failed", nil, "", "创建 SSH 输入管道失败："+sErr.Error(), false)
		}
		defer stdinWriter.Close()
	}

	var stdinMu sync.Mutex
	stdinClosed := false
	remoteSigSent := ""
	var remoteSigMu sync.Mutex

	if sockLn != nil {
		mux := http.NewServeMux()
		ws.registerWaitHandler(mux, id)
		mux.HandleFunc("POST /write", func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
			closeEOF := r.URL.Query().Get("eof") == "1"
			stdinMu.Lock()
			defer stdinMu.Unlock()
			if stdinWriter == nil || stdinClosed {
				if len(data) > 0 {
					http.Error(w, "当前任务标准输入已关闭", 400)
					return
				}
				w.WriteHeader(200)
				return
			}
			if len(data) > 0 {
				if _, wErr := stdinWriter.Write(data); wErr != nil {
					http.Error(w, wErr.Error(), 400)
					return
				}
			}
			if closeEOF {
				_ = stdinWriter.Close()
				stdinClosed = true
			}
			w.WriteHeader(200)
		})
		mux.HandleFunc("POST /signal", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Signal string `json:"signal"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			sigUpper := strings.ToUpper(strings.TrimSpace(req.Signal))
			if sigUpper == "EOF" {
				stdinMu.Lock()
				if stdinWriter != nil && !stdinClosed {
					_ = stdinWriter.Close()
					stdinClosed = true
				}
				stdinMu.Unlock()
				w.WriteHeader(200)
				return
			}
			sFull, ok := normalizeSignalName(sigUpper)
			if !ok {
				http.Error(w, "不支持的信号："+req.Signal, 400)
				return
			}
			remoteSigMu.Lock()
			if sFull != "SIGTSTP" && sFull != "SIGCONT" {
				remoteSigSent = sFull
			}
			remoteSigMu.Unlock()
			if sFull != "SIGTSTP" && sFull != "SIGCONT" && cmd.Process != nil {
				killProcessGroup(cmd.Process.Pid)
			}
			w.WriteHeader(200)
		})
		ctrlSrv := &http.Server{Handler: wrapCtrl(mux), ReadHeaderTimeout: 3 * time.Second}
		go func() { _ = ctrlSrv.Serve(sockLn) }()
		defer ctrlSrv.Close()
	}

	ok, markErr := s.markDispatched(id)
	if markErr != nil {
		return markErr
	}
	if !ok {
		return s.finish(id, "cancelled", nil, "", "执行前已取消", false)
	}
	if err := cmd.Start(); err != nil {
		return s.finishBeforeStart(id, "failed", "启动 Windows SSH 命令失败："+err.Error())
	}
	s.Mux.registerActiveSSH(id, cmd.Process.Pid)
	defer s.Mux.registerActiveSSH(id, 0)

	initCwd := j.Spec.Cwd
	if initCwd == "" || initCwd == "." {
		initCwd = n.DefaultCwd
	}
	res, err := s.DB.Exec(
		"UPDATE jobs SET state='running',pid=?,cwd=?,updated=? WHERE id=? AND state='starting' AND cancel_requested=0",
		cmd.Process.Pid, initCwd, time.Now().UnixMilli(), id,
	)
	if err != nil {
		killProcessGroup(cmd.Process.Pid)
		return err
	}
	if nr, _ := res.RowsAffected(); nr != 1 {
		killProcessGroup(cmd.Process.Pid)
		_ = cmd.Wait()
		return s.finish(id, "cancelled", nil, "", "启动后收到取消", false)
	}
	s.Mux.setState(n.Name, ConnStateReady, "")

	if len(initStdin) > 0 && stdinWriter != nil {
		go func() {
			stdinMu.Lock()
			defer stdinMu.Unlock()
			if !stdinClosed {
				_, _ = stdinWriter.Write(initStdin)
				if j.Mode == "exec" || j.Spec.StdinEOF {
					_ = stdinWriter.Close()
					stdinClosed = true
				}
			}
		}()
	}

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		var dst io.Writer = fw.streamAdapter(StreamStdout)
		if j.Persistent {
			dst = &osc133Filter{dst: dst, onMark: onPromptMark}
		}
		_, _ = io.Copy(dst, stdoutPipe)
	}()
	go func() {
		defer ioWG.Done()
		_, _ = io.Copy(fw.streamAdapter(StreamStderr), stderrPipe)
	}()

	done := make(chan error, 1)
	go func() {
		ioWG.Wait()
		done <- cmd.Wait()
	}()

	stopped := atomic.Bool{}
	return s.superviseLoop(id, j, func() int { return cmd.Process.Pid }, done, func() (*int, string) {
		if cmd.ProcessState != nil {
			code := cmd.ProcessState.ExitCode()
			remoteSigMu.Lock()
			rs := remoteSigSent
			remoteSigMu.Unlock()
			if rs != "" && code != 0 {
				return &code, rs
			}
			return &code, ""
		}
		return nil, ""
	}, f, fw, &stopped)
}

func (s *Store) workerNativeSSHPipe(id string, j Job, n Node, sshBin string, initStdin []byte, f *os.File, fw *framedWriter, sockLn net.Listener, wrapCtrl func(http.Handler) http.Handler, ws *workerEventState, onPromptMark func(int, string)) error {
	pidFile := "/tmp/qr-pid-" + id[:16]
	sudoPass := ""
	if !j.Persistent && CommandUsesSudo(j.Spec) {
		if pw, ok := s.readSudoPassword(n.Name); ok && pw != "" {
			sudoPass = pw
		}
	}
	hasSudoPass := sudoPass != ""
	var script strings.Builder
	if hasSudoPass {
		script.WriteString("_mt_sd=$(mktemp -d) && chmod 700 \"$_mt_sd\"\n")
		script.WriteString("trap 'rm -rf \"$_mt_sd\"' EXIT HUP INT TERM\n")
		script.WriteString("IFS= read -r _mt_sp\n")
		script.WriteString("printf '%s\n' \"$_mt_sp\" > \"$_mt_sd/.pw\" && chmod 600 \"$_mt_sd/.pw\"\n")
		script.WriteString("printf '#!/bin/sh\ncat \"%s/.pw\"\n' \"$_mt_sd\" > \"$_mt_sd/askpass\" && chmod 700 \"$_mt_sd/askpass\"\n")
		script.WriteString("printf '#!/bin/sh\nexec /usr/bin/sudo -A \"$@\"\n' > \"$_mt_sd/sudo\" && chmod 700 \"$_mt_sd/sudo\"\n")
		script.WriteString("unset _mt_sp\n")
		script.WriteString("export SUDO_ASKPASS=\"$_mt_sd/askpass\" PATH=\"$_mt_sd:$PATH\"\n")
	}
	script.WriteString(buildRemoteEnvExports(j.Spec.Env))
	script.WriteString(buildRemoteCdSnippet(n.DefaultCwd, j.Spec.Cwd) + " || exit 126\n")
	if j.Persistent {
		script.WriteString("echo $$ > " + shellQuote(pidFile) + "\n")
		script.WriteString("trap 'rm -f " + shellQuote(pidFile) + "' EXIT HUP INT TERM\n")
		script.WriteString(`"${SHELL:-/bin/sh}" -l` + "\n")
	} else {
		script.WriteString("echo $$ > " + shellQuote(pidFile) + "\n")
		if j.Spec.Command != "" {
			userCmd := j.Spec.Command
			if hasSudoPass {
				userCmd = `sudo() { /usr/bin/sudo -A "$@"; }; ` + userCmd
			}
			script.WriteString(`"${SHELL:-/bin/sh}" -lc ` + shellQuote(userCmd) + "\n")
		} else {
			quoted := make([]string, 0, len(j.Spec.Argv))
			for _, a := range j.Spec.Argv {
				quoted = append(quoted, shellQuote(a))
			}
			script.WriteString(strings.Join(quoted, " ") + "\n")
		}
		script.WriteString("ec=$?; rm -f " + shellQuote(pidFile) + "; exit $ec\n")
	}

	if hasSudoPass {
		prefix := append([]byte(sudoPass), '\n')
		initStdin = append(prefix, initStdin...)
	}
	needStdin := j.Mode == "stream" || j.Persistent || len(initStdin) > 0
	args := []string{"-T"}
	if !needStdin {
		args = append(args, "-n")
	}
	args = append(args, s.Mux.MuxArgs(n, true)...)
	args = append(args, n.SSHTarget, "sh -c "+shellQuote(script.String()))

	cmd := exec.Command(sshBin, args...)
	cmd.Env = cleanEnv()
	setPgidSysProcAttr(cmd)
	stdoutPipe, e1 := cmd.StdoutPipe()
	stderrPipe, e2 := cmd.StderrPipe()
	if e1 != nil || e2 != nil {
		return s.finish(id, "failed", nil, "", "创建 SSH 输出管道失败", false)
	}
	var stdinWriter io.WriteCloser
	if needStdin {
		var sErr error
		stdinWriter, sErr = cmd.StdinPipe()
		if sErr != nil {
			return s.finish(id, "failed", nil, "", "创建 SSH 输入管道失败："+sErr.Error(), false)
		}
		defer stdinWriter.Close()
	}

	var stdinMu sync.Mutex
	stdinClosed := false
	remoteSigSent := ""
	var remoteSigMu sync.Mutex

	sendRemoteSignal := func(sigName string) error {
		sigClean := strings.TrimPrefix(sigName, "SIG")
		remKill := fmt.Sprintf(`if [ -f %s ]; then p=$(cat %s 2>/dev/null); if [ -n "$p" ]; then kill -s %s $(pgrep -P "$p" 2>/dev/null) "$p" 2>/dev/null || true; fi; fi`,
			shellQuote(pidFile), shellQuote(pidFile), sigClean)
		kArgs := append([]string{"-n", "-T"}, s.Mux.MuxArgs(n, true)...)
		kArgs = append(kArgs, n.SSHTarget, remKill)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		kc := exec.CommandContext(ctx, sshBin, kArgs...)
		kc.Env = cleanEnv()
		return kc.Run()
	}

	if sockLn != nil {
		mux := http.NewServeMux()
		ws.registerWaitHandler(mux, id)
		mux.HandleFunc("POST /write", func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
			closeEOF := r.URL.Query().Get("eof") == "1"
			stdinMu.Lock()
			defer stdinMu.Unlock()
			if stdinWriter == nil || stdinClosed {
				if len(data) > 0 {
					http.Error(w, "当前任务标准输入已关闭", 400)
					return
				}
				w.WriteHeader(200)
				return
			}
			if len(data) > 0 {
				if _, wErr := stdinWriter.Write(data); wErr != nil {
					http.Error(w, wErr.Error(), 400)
					return
				}
			}
			if closeEOF {
				_ = stdinWriter.Close()
				stdinClosed = true
			}
			w.WriteHeader(200)
		})
		mux.HandleFunc("POST /signal", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Signal string `json:"signal"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			sigUpper := strings.ToUpper(strings.TrimSpace(req.Signal))
			if sigUpper == "EOF" {
				stdinMu.Lock()
				if stdinWriter != nil && !stdinClosed {
					_ = stdinWriter.Close()
					stdinClosed = true
				}
				stdinMu.Unlock()
				w.WriteHeader(200)
				return
			}
			sFull, ok := normalizeSignalName(sigUpper)
			if !ok {
				http.Error(w, "不支持的信号："+req.Signal, 400)
				return
			}
			remoteSigMu.Lock()
			if sFull != "SIGTSTP" && sFull != "SIGCONT" {
				remoteSigSent = sFull
			}
			remoteSigMu.Unlock()
			_ = sendRemoteSignal(sFull)
			if sFull == "SIGKILL" {
				killProcessGroup(cmd.Process.Pid)
			}
			w.WriteHeader(200)
		})
		ctrlSrv := &http.Server{Handler: wrapCtrl(mux), ReadHeaderTimeout: 3 * time.Second}
		go func() { _ = ctrlSrv.Serve(sockLn) }()
		defer ctrlSrv.Close()
	}

	ok, markErr := s.markDispatched(id)
	if markErr != nil {
		return markErr
	}
	if !ok {
		return s.finish(id, "cancelled", nil, "", "执行前已取消", false)
	}
	if err := cmd.Start(); err != nil {
		return s.finishBeforeStart(id, "failed", "启动 SSH 命令失败："+err.Error())
	}
	s.Mux.registerActiveSSH(id, cmd.Process.Pid)
	defer s.Mux.registerActiveSSH(id, 0)

	initCwd := j.Spec.Cwd
	if initCwd == "" || initCwd == "." {
		initCwd = n.DefaultCwd
	}
	res, err := s.DB.Exec(
		"UPDATE jobs SET state='running',pid=?,cwd=?,updated=? WHERE id=? AND state='starting' AND cancel_requested=0",
		cmd.Process.Pid, initCwd, time.Now().UnixMilli(), id,
	)
	if err != nil {
		killProcessGroup(cmd.Process.Pid)
		return err
	}
	if nr, _ := res.RowsAffected(); nr != 1 {
		killProcessGroup(cmd.Process.Pid)
		_ = cmd.Wait()
		return s.finish(id, "cancelled", nil, "", "启动后收到取消", false)
	}
	s.Mux.setState(n.Name, ConnStateReady, "")

	if len(initStdin) > 0 && stdinWriter != nil {
		go func() {
			stdinMu.Lock()
			defer stdinMu.Unlock()
			if !stdinClosed {
				_, _ = stdinWriter.Write(initStdin)
				if j.Mode == "exec" || j.Spec.StdinEOF {
					_ = stdinWriter.Close()
					stdinClosed = true
				}
			}
		}()
	}

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		var dst io.Writer = fw.streamAdapter(StreamStdout)
		if j.Persistent {
			dst = &osc133Filter{dst: dst, onMark: onPromptMark}
		}
		_, _ = io.Copy(dst, stdoutPipe)
	}()
	go func() {
		defer ioWG.Done()
		_, _ = io.Copy(fw.streamAdapter(StreamStderr), stderrPipe)
	}()

	done := make(chan error, 1)
	go func() {
		ioWG.Wait()
		done <- cmd.Wait()
	}()

	stopped := atomic.Bool{}
	return s.superviseLoop(id, j, func() int { return cmd.Process.Pid }, done, func() (*int, string) {
		if cmd.ProcessState != nil {
			code := cmd.ProcessState.ExitCode()
			remoteSigMu.Lock()
			rs := remoteSigSent
			remoteSigMu.Unlock()
			if code > 128 && code <= 160 {
				sigStr := signalNameFromExitOffset(code - 128)
				return &code, sigStr
			}
			if rs != "" && code != 0 {
				return &code, rs
			}
			return &code, ""
		}
		return nil, ""
	}, f, fw, &stopped)
}

func (s *Store) workerReliableSSH(id string, j Job, n Node, sshBin string, initStdin []byte, f *os.File, fw *framedWriter, sockLn net.Listener, wrapCtrl func(http.Handler) http.Handler, ws *workerEventState, onPromptMark func(int, string)) error {
	remDirExpr := `"$HOME/.cache/magterm-remote/` + id + `"`
	keepLiveStdin := (j.Mode == "stream" || j.Persistent) && !j.Spec.StdinEOF
	hasStaticStdin := !keepLiveStdin && len(initStdin) > 0
	sudoPass := ""
	if CommandUsesSudo(j.Spec) {
		if pw, ok := s.readSudoPassword(n.Name); ok && pw != "" {
			sudoPass = pw
		}
	}
	hasSudoPass := sudoPass != ""

	var runSh strings.Builder
	runSh.WriteString("#!/bin/sh\n")
	runSh.WriteString("d=" + remDirExpr + "\n")
	if hasSudoPass {
		runSh.WriteString("export SUDO_ASKPASS=\"$d/askpass\" PATH=\"$d:$PATH\"\n")
	}
	runSh.WriteString(buildRemoteEnvExports(j.Spec.Env))
	runSh.WriteString(buildRemoteCdSnippet(n.DefaultCwd, j.Spec.Cwd) + " || { echo 126 > \"$d/exit.tmp\"; mv \"$d/exit.tmp\" \"$d/exit\"; exit 126; }\n")

	var cmdBody string
	if j.Persistent {
		cmdBody = `"${SHELL:-/bin/sh}" -l`
	} else if j.Spec.Command != "" {
		userCmd := j.Spec.Command
		if hasSudoPass {
			userCmd = `sudo() { /usr/bin/sudo -A "$@"; }; ` + userCmd
		}
		cmdBody = `"${SHELL:-/bin/sh}" -lc ` + shellQuote(userCmd)
	} else {
		quoted := make([]string, 0, len(j.Spec.Argv))
		for _, a := range j.Spec.Argv {
			quoted = append(quoted, shellQuote(a))
		}
		cmdBody = strings.Join(quoted, " ")
	}

	stdinRedir := "</dev/null"
	if keepLiveStdin {
		stdinRedir = "<\"$d/in.fifo\""
	} else if hasStaticStdin {
		stdinRedir = "<\"$d/in.data\""
	}

	runSh.WriteString("( " + cmdBody + " ) " + stdinRedir + " >\"$d/out\" 2>\"$d/err\" &\n")
	runSh.WriteString("child=$!\necho \"$child\" > \"$d/child.pid\"\nwait \"$child\"\nec=$?\n")
	runSh.WriteString("if [ -f \"$d/keeper.pid\" ]; then kill $(cat \"$d/keeper.pid\" 2>/dev/null) 2>/dev/null || true; fi\n")
	if hasSudoPass {
		runSh.WriteString("rm -f \"$d/.pw\" \"$d/askpass\" \"$d/sudo\"\n")
	}
	runSh.WriteString("echo \"$ec\" > \"$d/exit.tmp\" && mv \"$d/exit.tmp\" \"$d/exit\"\n")

	var boot strings.Builder
	boot.WriteString("set -e\n")
	boot.WriteString("d=" + remDirExpr + "\n")
	boot.WriteString("mkdir -p \"$HOME/.cache/magterm-remote\"; mkdir \"$d\" || { echo 'MT_ALREADY: remote job exists; inspect before retry'; exit 125; }; chmod 700 \"$d\"\n")
	boot.WriteString(": > \"$d/out\"; : > \"$d/err\"\n")
	boot.WriteString("(" + buildRemoteCdSnippet(n.DefaultCwd, j.Spec.Cwd) + " && pwd -P > \"$d/cwd\") || { rm -rf \"$d\"; echo 'MT_ERR:工作目录不存在'; exit 126; }\n")
	if hasSudoPass {
		boot.WriteString("IFS= read -r _mt_sp\n")
		boot.WriteString("printf '%s\n' \"$_mt_sp\" > \"$d/.pw\" && chmod 600 \"$d/.pw\"\n")
		boot.WriteString("printf '#!/bin/sh\ncat \"%s/.pw\"\n' \"$d\" > \"$d/askpass\" && chmod 700 \"$d/askpass\"\n")
		boot.WriteString("printf '#!/bin/sh\nexec /usr/bin/sudo -A \"$@\"\n' > \"$d/sudo\" && chmod 700 \"$d/sudo\"\n")
		boot.WriteString("unset _mt_sp\n")
	}
	if hasStaticStdin {
		boot.WriteString("cat > \"$d/in.data\"\n")
	}
	if keepLiveStdin {
		boot.WriteString("mkfifo \"$d/in.fifo\"\n")
		boot.WriteString("(trap '' HUP; sh -c 'while [ ! -f \"'\"$d\"'/eof\" ]; do (usleep 150000 2>/dev/null || sleep 0.15 2>/dev/null || sleep 1); done' >\"$d/in.fifo\" </dev/null 2>/dev/null) & echo $! > \"$d/keeper.pid\"\n")
	}
	boot.WriteString("cat > \"$d/run.sh\" <<'__MT_RUN_SH__'\n")
	boot.WriteString(runSh.String())
	boot.WriteString("__MT_RUN_SH__\nchmod 700 \"$d/run.sh\"\n")
	boot.WriteString("(trap '' HUP; exec sh \"$d/run.sh\" </dev/null >/dev/null 2>&1) &\nsup=$!\necho \"$sup\" > \"$d/sup.pid\"\n")
	boot.WriteString("printf 'PID=%s\\nCWD=%s\\n' \"$sup\" \"$(cat \"$d/cwd\")\"\n")

	needLaunchStdin := hasStaticStdin || hasSudoPass
	lArgs := []string{"-T"}
	if !needLaunchStdin {
		lArgs = append(lArgs, "-n")
	}
	lArgs = append(lArgs, s.Mux.MuxArgs(n, true)...)
	lArgs = append(lArgs, n.SSHTarget, "sh -c "+shellQuote(boot.String()))

	launchCtx, launchCancel := context.WithTimeout(context.Background(), 15*time.Second)
	lCmd := exec.CommandContext(launchCtx, sshBin, lArgs...)
	lCmd.Env = cleanEnv()
	if hasSudoPass {
		var payload bytes.Buffer
		payload.WriteString(sudoPass)
		payload.WriteByte('\n')
		if hasStaticStdin {
			payload.Write(initStdin)
		}
		lCmd.Stdin = &payload
	} else if hasStaticStdin {
		lCmd.Stdin = bytes.NewReader(initStdin)
	}
	ok, markErr := s.markDispatched(id)
	if markErr != nil {
		launchCancel()
		return markErr
	}
	if !ok {
		launchCancel()
		return s.finish(id, "cancelled", nil, "", "执行前已取消", false)
	}
	launchOut, launchErr := lCmd.CombinedOutput()
	launchCancel()
	if launchErr != nil {
		if lCmd.Process == nil {
			return s.finishBeforeStart(id, "failed", launchErr.Error())
		}
		outStr := strings.TrimSpace(string(launchOut))
		if idx := strings.Index(outStr, "MT_ERR:"); idx >= 0 {
			return s.finishBeforeStart(id, "failed", outStr[idx+7:])
		}
		return s.finish(id, "failed", nil, "", "启动 Reliable SSH 远端守护任务失败："+launchErr.Error(), false)
	}

	remPID := 0
	remCwd := n.DefaultCwd
	for _, ln := range strings.Split(strings.TrimSpace(string(launchOut)), "\n") {
		if v, ok := strings.CutPrefix(ln, "PID="); ok {
			remPID, _ = strconv.Atoi(strings.TrimSpace(v))
		} else if v, ok := strings.CutPrefix(ln, "CWD="); ok && strings.TrimSpace(v) != "" {
			remCwd = strings.TrimSpace(v)
		}
	}

	var stdinMu sync.Mutex
	stdinClosed := !keepLiveStdin
	var remoteSigMu sync.Mutex
	remoteSigSent := ""

	runRemoteControl := func(script string, stdinBytes []byte) error {
		cArgs := []string{"-T"}
		if stdinBytes == nil {
			cArgs = append(cArgs, "-n")
		}
		cArgs = append(cArgs, s.Mux.MuxArgs(n, true)...)
		cArgs = append(cArgs, n.SSHTarget, "sh -c "+shellQuote(script))
		cCtx, cCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cCancel()
		c := exec.CommandContext(cCtx, sshBin, cArgs...)
		c.Env = cleanEnv()
		if stdinBytes != nil {
			c.Stdin = bytes.NewReader(stdinBytes)
		}
		return c.Run()
	}

	killRemoteJob := func(sigClean string) {
		sc := fmt.Sprintf(`d=%s; if [ -f "$d/child.pid" ]; then c=$(cat "$d/child.pid" 2>/dev/null); if [ -n "$c" ]; then kill -s %s $(pgrep -P "$c" 2>/dev/null) "$c" 2>/dev/null || true; fi; fi`,
			remDirExpr, sigClean)
		_ = runRemoteControl(sc, nil)
	}

	if sockLn != nil {
		mux := http.NewServeMux()
		ws.registerWaitHandler(mux, id)
		mux.HandleFunc("POST /write", func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
			closeEOF := r.URL.Query().Get("eof") == "1"
			stdinMu.Lock()
			defer stdinMu.Unlock()
			if stdinClosed {
				if len(data) > 0 {
					http.Error(w, "当前任务标准输入已关闭", 400)
					return
				}
				w.WriteHeader(200)
				return
			}
			if len(data) > 0 {
				sc := fmt.Sprintf(`d=%s; [ -p "$d/in.fifo" ] && cat >> "$d/in.fifo"`, remDirExpr)
				if wErr := runRemoteControl(sc, data); wErr != nil {
					http.Error(w, wErr.Error(), 400)
					return
				}
			}
			if closeEOF {
				sc := fmt.Sprintf(`d=%s; touch "$d/eof"; if [ -f "$d/keeper.pid" ]; then kill $(cat "$d/keeper.pid" 2>/dev/null) 2>/dev/null || true; fi`, remDirExpr)
				_ = runRemoteControl(sc, nil)
				stdinClosed = true
			}
			w.WriteHeader(200)
		})
		mux.HandleFunc("POST /signal", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Signal string `json:"signal"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			sigUpper := strings.ToUpper(strings.TrimSpace(req.Signal))
			if sigUpper == "EOF" {
				stdinMu.Lock()
				if !stdinClosed {
					sc := fmt.Sprintf(`d=%s; touch "$d/eof"; if [ -f "$d/keeper.pid" ]; then kill $(cat "$d/keeper.pid" 2>/dev/null) 2>/dev/null || true; fi`, remDirExpr)
					_ = runRemoteControl(sc, nil)
					stdinClosed = true
				}
				stdinMu.Unlock()
				w.WriteHeader(200)
				return
			}
			sFull, ok := normalizeSignalName(sigUpper)
			if !ok {
				http.Error(w, "不支持的信号："+req.Signal, 400)
				return
			}
			remoteSigMu.Lock()
			if sFull != "SIGTSTP" && sFull != "SIGCONT" {
				remoteSigSent = sFull
			}
			remoteSigMu.Unlock()
			killRemoteJob(strings.TrimPrefix(sFull, "SIG"))
			w.WriteHeader(200)
		})
		ctrlSrv := &http.Server{Handler: wrapCtrl(mux), ReadHeaderTimeout: 3 * time.Second}
		go func() { _ = ctrlSrv.Serve(sockLn) }()
		defer ctrlSrv.Close()
	}

	res, err := s.DB.Exec(
		"UPDATE jobs SET state='running',pid=?,cwd=?,updated=? WHERE id=? AND state='starting' AND cancel_requested=0",
		remPID, remCwd, time.Now().UnixMilli(), id,
	)
	if err != nil {
		killRemoteJob("KILL")
		return err
	}
	if nr, _ := res.RowsAffected(); nr != 1 {
		killRemoteJob("KILL")
		_ = runRemoteControl("rm -rf "+remDirExpr, nil)
		return s.finish(id, "cancelled", nil, "", "启动后收到取消", false)
	}
	s.Mux.setState(n.Name, ConnStateReady, "")

	if keepLiveStdin && len(initStdin) > 0 {
		go func() {
			stdinMu.Lock()
			defer stdinMu.Unlock()
			if !stdinClosed {
				_ = runRemoteControl(fmt.Sprintf(`d=%s; [ -p "$d/in.fifo" ] && cat >> "$d/in.fifo"`, remDirExpr), initStdin)
			}
		}()
	}

	var outOff, errOff atomic.Int64
	var followerMu sync.Mutex
	var activeFollower *exec.Cmd
	var finalExitCode *int
	stopRequested := atomic.Bool{}

	done := make(chan error, 1)
	go func() {
		defer s.Mux.registerActiveSSH(id, 0)
		var outDst io.Writer = fw.streamAdapter(StreamStdout)
		if j.Persistent {
			outDst = &osc133Filter{dst: outDst, onMark: onPromptMark}
		}
		errDst := fw.streamAdapter(StreamStderr)

		for !stopRequested.Load() {
			curOut := outOff.Load()
			curErr := errOff.Load()
			followScript := fmt.Sprintf(`d=%s
[ -d "$d" ] || exit 44
tail -c +%d -f "$d/out" 2>/dev/null &
tp1=$!
tail -c +%d -f "$d/err" >&2 2>/dev/null &
tp2=$!
trap 'kill $tp1 $tp2 2>/dev/null' EXIT INT TERM HUP
while [ ! -f "$d/exit" ]; do
  usleep 40000 2>/dev/null || sleep 0.04 2>/dev/null || sleep 1
done
usleep 50000 2>/dev/null || sleep 0.05 2>/dev/null || sleep 1
kill $tp1 $tp2 2>/dev/null || true
wait $tp1 $tp2 2>/dev/null || true
exit 0
`, remDirExpr, curOut+1, curErr+1)

			fArgs := append([]string{"-n", "-T"}, s.Mux.MuxArgs(n, true)...)
			fArgs = append(fArgs, n.SSHTarget, "sh -c "+shellQuote(followScript))
			fCmd := exec.Command(sshBin, fArgs...)
			fCmd.Env = cleanEnv()
			setPgidSysProcAttr(fCmd)
			so, _ := fCmd.StdoutPipe()
			se, _ := fCmd.StderrPipe()

			if startErr := fCmd.Start(); startErr == nil {
				followerMu.Lock()
				activeFollower = fCmd
				followerMu.Unlock()
				s.Mux.registerActiveSSH(id, fCmd.Process.Pid)

				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					buf := make([]byte, 32768)
					for {
						nr, rErr := so.Read(buf)
						if nr > 0 {
							_, _ = outDst.Write(buf[:nr])
							outOff.Add(int64(nr))
						}
						if rErr != nil {
							break
						}
					}
				}()
				go func() {
					defer wg.Done()
					buf := make([]byte, 32768)
					for {
						nr, rErr := se.Read(buf)
						if nr > 0 {
							_, _ = errDst.Write(buf[:nr])
							errOff.Add(int64(nr))
						}
						if rErr != nil {
							break
						}
					}
				}()
				wg.Wait()
				_ = fCmd.Wait()
			}

			if stopRequested.Load() {
				done <- nil
				return
			}

			fExit := -1
			if fCmd.ProcessState != nil {
				fExit = fCmd.ProcessState.ExitCode()
			}
			if fExit != 0 {
				s.Mux.DropMux(n)
				s.Mux.setState(n.Name, ConnStateReconnecting, "SSH 流中断，正在重连并续传字节流")
			}

			reconnectedToRunning := false
			for attempt := range 40 {
				if stopRequested.Load() {
					done <- nil
					return
				}
				if attempt > 0 || fExit != 0 {
					time.Sleep(time.Duration(min(120*(attempt+1), 1000)) * time.Millisecond)
				}
				checkScript := fmt.Sprintf(`d=%s; if [ ! -d "$d" ]; then echo MISSING; elif [ -f "$d/exit" ]; then printf 'EXIT=%%s\n' "$(cat "$d/exit")"; else echo RUNNING; fi`, remDirExpr)
				cArgs := append([]string{"-n", "-T"}, s.Mux.MuxArgs(n, true)...)
				cArgs = append(cArgs, n.SSHTarget, "sh -c "+shellQuote(checkScript))
				cCtx, cCancel := context.WithTimeout(context.Background(), 4*time.Second)
				cCmd := exec.CommandContext(cCtx, sshBin, cArgs...)
				cCmd.Env = cleanEnv()
				cOut, cErr := cCmd.Output()
				cCancel()
				if cErr != nil {
					s.Mux.DropMux(n)
					continue
				}
				s.Mux.setState(n.Name, ConnStateReady, "")
				statusLine := strings.TrimSpace(string(cOut))
				if statusLine == "RUNNING" {
					reconnectedToRunning = true
					break
				}
				if codeStr, ok := strings.CutPrefix(statusLine, "EXIT="); ok {
					drainScript := fmt.Sprintf(`d=%s; tail -c +%d "$d/out" 2>/dev/null; tail -c +%d "$d/err" >&2 2>/dev/null; rm -rf "$d"`,
						remDirExpr, outOff.Load()+1, errOff.Load()+1)
					dArgs := append([]string{"-n", "-T"}, s.Mux.MuxArgs(n, true)...)
					dArgs = append(dArgs, n.SSHTarget, "sh -c "+shellQuote(drainScript))
					dCtx, dCancel := context.WithTimeout(context.Background(), 5*time.Second)
					dCmd := exec.CommandContext(dCtx, sshBin, dArgs...)
					dCmd.Env = cleanEnv()
					var remOut, remErr bytes.Buffer
					dCmd.Stdout = &remOut
					dCmd.Stderr = &remErr
					_ = dCmd.Run()
					dCancel()
					if remOut.Len() > 0 {
						_, _ = outDst.Write(remOut.Bytes())
						outOff.Add(int64(remOut.Len()))
					}
					if remErr.Len() > 0 {
						_, _ = errDst.Write(remErr.Bytes())
						errOff.Add(int64(remErr.Len()))
					}
					ec, _ := strconv.Atoi(strings.TrimSpace(codeStr))
					finalExitCode = &ec
					if ec != 0 {
						done <- fmt.Errorf("exit status %d", ec)
					} else {
						done <- nil
					}
					return
				}
				done <- errors.New("远端任务状态目录已丢失")
				return
			}
			if !reconnectedToRunning {
				s.Mux.setState(n.Name, ConnStateOffline, "SSH 断线重连超时")
				done <- errors.New("SSH 断线重连超时，远端任务仍在后台运行")
				return
			}
		}
		done <- nil
	}()

	var timeoutCh <-chan time.Time
	var timer *time.Timer
	if !j.Spec.NoTimeout && j.Spec.TimeoutS > 0 {
		timer = time.NewTimer(time.Duration(j.Spec.TimeoutS) * time.Second)
		defer timer.Stop()
		timeoutCh = timer.C
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	heartbeat := time.Now()
	state := "succeeded"
	detail := ""
	var runErr error

	killAll := func() {
		stopRequested.Store(true)
		followerMu.Lock()
		fc := activeFollower
		followerMu.Unlock()
		if fc != nil && fc.Process != nil {
			killProcessGroup(fc.Process.Pid)
		}
		killRemoteJob("TERM")
		time.Sleep(80 * time.Millisecond)
		killRemoteJob("KILL")
		_ = runRemoteControl("rm -rf "+remDirExpr, nil)
	}

waitReliable:
	for {
		select {
		case runErr = <-done:
			break waitReliable
		case <-timeoutCh:
			state = "timed_out"
			detail = "执行超时"
			killAll()
			<-done
			break waitReliable
		case <-tick.C:
			current, e := s.Job(Admin, id)
			if e != nil || current.CancelRequested || current.State != "running" {
				state = "cancelled"
				detail = "任务已取消"
				killAll()
				<-done
				break waitReliable
			}
			if time.Since(heartbeat) >= time.Second {
				_, _ = s.DB.Exec("UPDATE jobs SET updated=? WHERE id=? AND state='running'", time.Now().UnixMilli(), id)
				heartbeat = time.Now()
			}
		}
	}

	var sigStr string
	if finalExitCode != nil {
		ec := *finalExitCode
		remoteSigMu.Lock()
		rs := remoteSigSent
		remoteSigMu.Unlock()
		if ec > 128 && ec <= 160 {
			sigStr = signalNameFromExitOffset(ec - 128)
		} else if rs != "" && ec != 0 {
			sigStr = rs
		}
	}
	if state == "succeeded" && runErr != nil {
		state = "failed"
		if finalExitCode == nil {
			detail = runErr.Error()
		}
	}
	_ = f.Sync()
	return s.finish(id, state, finalExitCode, sigStr, detail, fw.Truncated())
}

func (s *Store) superviseLoop(
	id string,
	j Job,
	pidFn func() int,
	done <-chan error,
	exitFn func() (*int, string),
	f *os.File,
	fw *framedWriter,
	userStopped *atomic.Bool,
) error {
	var timeoutCh <-chan time.Time
	var timer *time.Timer
	if !j.Spec.NoTimeout && j.Spec.TimeoutS > 0 {
		timer = time.NewTimer(time.Duration(j.Spec.TimeoutS) * time.Second)
		defer timer.Stop()
		timeoutCh = timer.C
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	heartbeat := time.Now()
	state := "succeeded"
	detail := ""
	var runErr error

loop:
	for {
		select {
		case runErr = <-done:
			break loop
		case <-timeoutCh:
			if userStopped != nil {
				userStopped.Store(true)
			}
			state = "timed_out"
			detail = "执行超时"
			if pid := pidFn(); pid > 0 {
				runErr = terminate(pid, done)
			}
			break loop
		case <-tick.C:
			current, e := s.Job(Admin, id)
			if e != nil || current.CancelRequested || current.State != "running" {
				if userStopped != nil {
					userStopped.Store(true)
				}
				state = "cancelled"
				detail = "任务已取消"
				if pid := pidFn(); pid > 0 {
					runErr = terminate(pid, done)
				}
				break loop
			}
			if time.Since(heartbeat) >= time.Second {
				if _, e = s.DB.Exec("UPDATE jobs SET updated=? WHERE id=? AND state='running'", time.Now().UnixMilli(), id); e != nil {
					if userStopped != nil {
						userStopped.Store(true)
					}
					state = "failed"
					detail = "任务心跳更新失败"
					if pid := pidFn(); pid > 0 {
						runErr = terminate(pid, done)
					}
					break loop
				}
				heartbeat = time.Now()
			}
		}
	}

	if userStopped == nil {
		if pid := pidFn(); pid > 0 {
			terminateProcessGroupTerm(pid)
		}
	}
	code, sigStr := exitFn()
	if state == "succeeded" && runErr != nil {
		state = "failed"
		if code == nil {
			detail = runErr.Error()
		}
	}
	_ = f.Sync()
	return s.finish(id, state, code, sigStr, detail, fw.Truncated())
}

// MCPCommand uses the same SSH control socket as terminal execution, without
// PTY, stdin suppression, login-shell banners, or a remote Magterm install.
func (s *Store) MCPCommand(n Node, program string, argv []string) (*exec.Cmd, error) {
	return s.MCPCommandConfig(n, program, argv, "", nil)
}
func (s *Store) MCPCommandConfig(n Node, program string, argv []string, cwd string, env map[string]string) (*exec.Cmd, error) {
	if !n.IsNativeSSH() || s.Mux == nil {
		return nil, ErrDenied
	}
	ssh, e := executable("ssh")
	if e != nil {
		return nil, e
	}
	words := []string{shellQuote(program)}
	for _, a := range argv {
		words = append(words, shellQuote(a))
	}
	args := append([]string{"-T"}, s.Mux.MuxArgs(n, true)...)
	// Use a POSIX shell explicitly for quoting and preserve stdin/stdout as JSON-RPC.
	remote := "exec "
	if cwd != "" {
		remote = "cd " + shellQuote(cwd) + " && exec "
	}
	if len(env) > 0 {
		remote += "env "
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			remote += shellQuote(k+"="+env[k]) + " "
		}
	}
	remote += strings.Join(words, " ")
	args = append(args, "--", n.SSHTarget, "/bin/sh -c "+shellQuote(remote))
	cmd := exec.Command(ssh, args...)
	cmd.Env = cleanEnv()
	return cmd, nil
}

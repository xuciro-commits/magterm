package engine

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
)

const sudoKeychainService = "dev.magterm.sudo"

var errSudoPasswordRequired = errors.New("目标系统要求管理员身份验证")

type NodeSudoResult struct {
	Node          string `json:"node"`
	Enabled       bool   `json:"enabled"`
	HasCredential bool   `json:"has_credential,omitempty"`
	NeedsPassword bool   `json:"needs_password,omitempty"`
	Passwordless  bool   `json:"passwordless,omitempty"`
}

// CommandUsesSudo reports whether spec invokes sudo as a shell command
// (ignoring quoted string literals, comments, and heredoc bodies).
func CommandUsesSudo(spec Spec) bool {
	if len(spec.Argv) > 0 {
		base := filepath.Base(strings.TrimSpace(spec.Argv[0]))
		if base == "sudo" {
			return true
		}
	}
	cmd := spec.Command
	if cmd == "" {
		return false
	}
	lines := strings.Split(cmd, "\n")
	var filtered []string
	var heredocDelim string
	for _, ln := range lines {
		if heredocDelim != "" {
			if strings.TrimSpace(ln) == heredocDelim {
				heredocDelim = ""
			}
			continue
		}
		filtered = append(filtered, ln)
		if idx := strings.Index(ln, "<<"); idx >= 0 {
			rest := strings.TrimSpace(ln[idx+2:])
			rest = strings.TrimPrefix(rest, "-")
			rest = strings.TrimSpace(rest)
			if len(rest) > 0 {
				q := rest[0]
				if q == '\'' || q == '"' {
					if endQ := strings.IndexByte(rest[1:], q); endQ > 0 {
						heredocDelim = rest[1 : 1+endQ]
					}
				} else {
					fields := strings.Fields(rest)
					if len(fields) > 0 {
						heredocDelim = fields[0]
					}
				}
			}
		}
	}
	cleaned := strings.Join(filtered, "\n")
	inSingle, inDouble, inComment := false, false, false
	atCmdPos := true
	n := len(cleaned)
	for i := 0; i < n; i++ {
		c := cleaned[i]
		if inComment {
			if c == '\n' {
				inComment = false
				atCmdPos = true
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' && i+1 < n {
				i++
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		switch c {
		case '#':
			inComment = true
			continue
		case '\'':
			inSingle = true
			atCmdPos = false
			continue
		case '"':
			inDouble = true
			atCmdPos = false
			continue
		case ';', '&', '|', '(', ')', '`', '\n':
			atCmdPos = true
			continue
		case ' ', '\t', '\r':
			continue
		}
		if atCmdPos {
			j := i
			for j < n && !unicode.IsSpace(rune(cleaned[j])) && !strings.ContainsRune(";&|()`\"'#", rune(cleaned[j])) {
				j++
			}
			word := cleaned[i:j]
			if word == "sudo" || strings.HasSuffix(word, "/sudo") {
				return true
			}
			if !strings.Contains(word, "=") {
				atCmdPos = false
			}
			i = j - 1
		}
	}
	return false
}

func (s *Store) useKeychainForSudo() bool {
	if s == nil || runtime.GOOS != "darwin" {
		return false
	}
	if s.sudoFileVault || os.Getenv("MAGTERM_SUDO_FILE_VAULT") == "1" {
		return false
	}
	return true
}

func (s *Store) sudoVaultPath(node string) string {
	safe := strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(node)
	return filepath.Join(s.Dir, "run", "sudo", safe+".key")
}

func (s *Store) saveSudoPassword(node, password string) error {
	if node == "" {
		node = "local"
	}
	if !s.useKeychainForSudo() {
		p := s.sudoVaultPath(node)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			return err
		}
		return os.WriteFile(p, []byte(password), 0600)
	}
	hexPW := hex.EncodeToString([]byte(password))
	line := fmt.Sprintf("add-generic-password -U -s %q -a %q -X %s\n", sudoKeychainService, node, hexPW)
	cmd := exec.Command("/usr/bin/security", "-i")
	cmd.Stdin = strings.NewReader(line)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("保存管理员凭据到钥匙串失败: %s (%w)", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func (s *Store) readSudoPassword(node string) (string, bool) {
	if node == "" {
		node = "local"
	}
	if !s.useKeychainForSudo() {
		b, err := os.ReadFile(s.sudoVaultPath(node))
		if err != nil {
			return "", false
		}
		return string(b), true
	}
	cmd := exec.Command("/usr/bin/security", "find-generic-password", "-s", sudoKeychainService, "-a", node, "-w")
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	pw := strings.TrimRight(string(out), "\r\n")
	return pw, true
}

func (s *Store) hasSudoPassword(node string) bool {
	if node == "" {
		node = "local"
	}
	if !s.useKeychainForSudo() {
		_, err := os.Stat(s.sudoVaultPath(node))
		return err == nil
	}
	return exec.Command("/usr/bin/security", "find-generic-password", "-s", sudoKeychainService, "-a", node).Run() == nil
}

func (s *Store) NodeSudoEnabled(node string) bool {
	if node == "" {
		node = "local"
	}
	if s == nil || s.DB == nil {
		return false
	}
	var enabled bool
	return s.DB.QueryRow("SELECT enabled FROM node_sudo WHERE node=?", node).Scan(&enabled) == nil && enabled
}

func (s *Store) SetNodeSudo(ctx context.Context, p Principal, node string, enabled bool, password string) (NodeSudoResult, error) {
	if !p.Admin {
		return NodeSudoResult{}, ErrDenied
	}
	node = strings.TrimSpace(node)
	if node == "" {
		node = "local"
	}
	var original Node
	if node != "local" {
		n, e := s.Node(node)
		if e != nil {
			return NodeSudoResult{}, e
		}
		if !n.IsNativeSSH() {
			return NodeSudoResult{}, errors.New("此接入方式不支持管理员权限开关")
		}
		original = n
	}

	passwordless := false
	hasCred := s.hasSudoPassword(node)

	if enabled {
		if password != "" {
			if err := s.verifyNodeSudoWithPassword(ctx, node, password); err != nil {
				return NodeSudoResult{}, err
			}
			if err := s.saveSudoPassword(node, password); err != nil {
				return NodeSudoResult{}, err
			}
			hasCred = true
		} else if stored, ok := s.readSudoPassword(node); ok && stored != "" {
			if err := s.verifyNodeSudoWithPassword(ctx, node, stored); err != nil {
				return NodeSudoResult{Node: node, Enabled: false, NeedsPassword: true}, nil
			}
			hasCred = true
		} else {
			if err := s.probeNodePasswordlessSudo(ctx, node); err != nil {
				if errors.Is(err, errSudoPasswordRequired) {
					return NodeSudoResult{Node: node, Enabled: false, NeedsPassword: true}, nil
				}
				return NodeSudoResult{}, err
			}
			passwordless = true
		}
	}

	tx, e := s.DB.Begin()
	if e != nil {
		return NodeSudoResult{}, e
	}
	defer tx.Rollback()
	if node != "local" {
		n, e := scanNode(tx.QueryRow("SELECT "+nodeSelectCols+" FROM nodes WHERE name=?", node))
		if e != nil {
			return NodeSudoResult{}, e
		}
		if n.Created != original.Created || n.SSHTarget != original.SSHTarget || n.SSHIdentity != original.SSHIdentity || n.SSHConfig != original.SSHConfig || n.SSHPort != original.SSHPort || n.Mode != original.Mode {
			return NodeSudoResult{}, errors.New("节点配置已变化，请重新验证")
		}
	}
	if _, e = tx.Exec("INSERT INTO node_sudo(node,enabled,updated) VALUES(?,?,?) ON CONFLICT(node) DO UPDATE SET enabled=excluded.enabled,updated=excluded.updated", node, enabled, time.Now().UnixMilli()); e != nil {
		return NodeSudoResult{}, e
	}
	action := "node.sudo.disable"
	if enabled {
		action = "node.sudo.enable"
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, action, node); e != nil {
		return NodeSudoResult{}, e
	}
	if e = tx.Commit(); e != nil {
		return NodeSudoResult{}, e
	}
	return NodeSudoResult{Node: node, Enabled: enabled, HasCredential: hasCred, Passwordless: passwordless}, nil
}

func (s *Store) probeNodePasswordlessSudo(ctx context.Context, node string) error {
	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	remote := node != "local"
	if !remote {
		if os.Geteuid() == 0 {
			return nil
		}
		cmd = exec.CommandContext(pctx, "/usr/bin/sudo", "-n", "true")
		cmd.Env = mergeEnv(cleanEnv(), map[string]string{"LC_ALL": "C"})
	} else {
		n, err := s.Node(node)
		if err != nil {
			return err
		}
		if !n.IsNativeSSH() {
			return errors.New("此接入方式不支持管理员权限验证")
		}
		sshBin, err := exec.LookPath("ssh")
		if err != nil {
			return errors.New("本机 SSH 程序不可用")
		}
		args := append([]string{"-T", "-n"}, s.Mux.MuxArgs(n, true)...)
		args = append(args, n.SSHTarget, `sh -c 'if [ "$(id -u)" = "0" ]; then exit 0; fi; LC_ALL=C sudo -n true'`)
		cmd = exec.CommandContext(pctx, sshBin, args...)
		cmd.Env = cleanEnv()
	}
	_, err := cmd.Output()
	if err == nil {
		return nil
	}
	if pctx.Err() != nil {
		return errors.New("sudo 验证超时或已取消；未开启权限")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nodeSudoProbeFailure(exit.ExitCode(), string(exit.Stderr), remote)
	}
	return errors.New("无法启动 sudo 验证；未开启权限")
}

func (s *Store) verifyNodeSudoWithPassword(ctx context.Context, node, password string) error {
	vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	remote := node != "local"
	if !remote {
		cmd = exec.CommandContext(vctx, "/usr/bin/sudo", "-S", "-p", "", "-k", "true")
		cmd.Env = mergeEnv(cleanEnv(), map[string]string{"LC_ALL": "C"})
	} else {
		n, err := s.Node(node)
		if err != nil {
			return err
		}
		sshBin, err := exec.LookPath("ssh")
		if err != nil {
			return errors.New("本机 SSH 程序不可用")
		}
		args := append([]string{"-T"}, s.Mux.MuxArgs(n, true)...)
		args = append(args, n.SSHTarget, "LC_ALL=C sudo -S -p '' -k true")
		cmd = exec.CommandContext(vctx, sshBin, args...)
		cmd.Env = cleanEnv()
	}
	cmd.Stdin = strings.NewReader(password + "\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if vctx.Err() != nil {
			return errors.New("管理员密码验证超时，请重试")
		}
		msg := strings.ToLower(stderr.String())
		if strings.Contains(msg, "not in the sudoers") || strings.Contains(msg, "not allowed") {
			return errors.New("目标系统未允许此账户使用 sudo")
		}
		return errors.New("管理员密码错误，请重新输入")
	}
	return nil
}

func nodeSudoProbeFailure(code int, stderr string, remote bool) error {
	if remote && code == 255 {
		return errors.New("SSH 连接失败；未能验证目标系统权限")
	}
	msg := strings.ToLower(stderr)
	if strings.Contains(msg, "a password is required") || strings.Contains(msg, "a terminal is required") || strings.Contains(msg, "no tty present") {
		return errSudoPasswordRequired
	}
	if strings.Contains(msg, "not in the sudoers") || strings.Contains(msg, "not allowed to execute") || strings.Contains(msg, "is not allowed to run") {
		return errors.New("目标系统未允许此账户执行管理员操作；未开启权限")
	}
	return errors.New("目标系统未通过非交互 sudo 验证；未开启权限")
}

// PrepareLocalSudoShim creates a 0700 ephemeral PATH shim + SUDO_ASKPASS script
// so chained `sudo` commands execute seamlessly without exposing the password in argv.
func PrepareLocalSudoShim(password string) (string, func(), error) {
	dir, err := os.MkdirTemp("", "mt-sudo-*")
	if err != nil {
		return "", nil, err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }

	askpass := filepath.Join(dir, "askpass")
	askBody := "#!/bin/sh\nprintf '%s\\n' " + shellQuote(password) + "\n"
	if err := os.WriteFile(askpass, []byte(askBody), 0700); err != nil {
		cleanup()
		return "", nil, err
	}
	realSudo := "/usr/bin/sudo"
	if p, err := exec.LookPath("sudo"); err == nil && p != "" {
		realSudo = p
	}
	shim := filepath.Join(dir, "sudo")
	shimBody := "#!/bin/sh\nexec " + shellQuote(realSudo) + " -A \"$@\"\n"
	if err := os.WriteFile(shim, []byte(shimBody), 0700); err != nil {
		cleanup()
		return "", nil, err
	}
	return dir, cleanup, nil
}

func injectLocalSudoEnv(env []string, sudoDir string) []string {
	askpass := filepath.Join(sudoDir, "askpass")
	out := make([]string, 0, len(env)+2)
	pathSet := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "SUDO_ASKPASS=") {
			continue
		}
		if strings.HasPrefix(kv, "PATH=") {
			out = append(out, "PATH="+sudoDir+":"+strings.TrimPrefix(kv, "PATH="))
			pathSet = true
			continue
		}
		out = append(out, kv)
	}
	if !pathSet {
		out = append(out, "PATH="+sudoDir+":/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin")
	}
	out = append(out, "SUDO_ASKPASS="+askpass)
	return out
}

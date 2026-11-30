package engine

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

type NodeSudoResult struct {
	Node         string `json:"node"`
	Enabled      bool   `json:"enabled"`
	Passwordless bool   `json:"passwordless,omitempty"`
}

// CommandUsesSudo reports whether spec invokes sudo as a shell command
// (best effort; not a shell parser or a security boundary).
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

func (s *Store) NodeSudoEnabled(node string) bool {
	if node == "" {
		node = "local"
	}
	var enabled bool
	return s.DB.QueryRow("SELECT enabled FROM node_sudo WHERE node=?", node).Scan(&enabled) == nil && enabled
}
func (s *Store) SetNodeSudo(ctx context.Context, p Principal, node string, enabled bool, password string) (NodeSudoResult, error) {
	if !p.Admin {
		return NodeSudoResult{}, ErrDenied
	}
	if password != "" {
		return NodeSudoResult{}, errors.New("不接收或保存管理员密码；请通过目标系统设置现有 sudo 授权")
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
			return NodeSudoResult{}, errors.New("此接入方式不支持直接 sudo 验证")
		}
		original = n
	}
	if enabled {
		if err := s.probeNodePasswordlessSudo(ctx, node); err != nil {
			return NodeSudoResult{}, err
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
	return NodeSudoResult{Node: node, Enabled: enabled, Passwordless: enabled}, nil
}

// The probe observes existing OS authority only. A successful check is
// session-specific and is not a promise of persistent passwordless sudo.
func (s *Store) probeNodePasswordlessSudo(ctx context.Context, node string) error {
	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	remote := node != "local"
	if !remote {
		cmd = exec.CommandContext(pctx, "/usr/bin/sudo", "-n", "true")
		cmd.Env = mergeEnv(cleanEnv(), map[string]string{"LC_ALL": "C"})
	} else {
		n, err := s.Node(node)
		if err != nil {
			return err
		}
		if !n.IsNativeSSH() {
			return errors.New("此接入方式不支持直接 sudo 验证")
		}
		sshBin, err := exec.LookPath("ssh")
		if err != nil {
			return errors.New("本机 SSH 程序不可用")
		}
		args := append([]string{"-T", "-n"}, s.Mux.MuxArgs(n, true)...)
		args = append(args, n.SSHTarget, "LC_ALL=C sudo -n true")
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

func nodeSudoProbeFailure(code int, stderr string, remote bool) error {
	if remote && code == 255 {
		return errors.New("SSH 连接失败；未能验证目标系统权限")
	}
	msg := strings.ToLower(stderr)
	if strings.Contains(msg, "a password is required") || strings.Contains(msg, "a terminal is required") || strings.Contains(msg, "no tty present") {
		return errors.New("目标系统要求管理员身份验证。另一个终端的 sudo 认证不会自动共享；本次未开启权限。")
	}
	if strings.Contains(msg, "not in the sudoers") || strings.Contains(msg, "not allowed to execute") || strings.Contains(msg, "is not allowed to run") {
		return errors.New("目标系统未允许此账户执行所请求的管理员操作；本次未开启权限。")
	}
	return errors.New("目标系统未通过非交互 sudo 验证；本次未开启权限。")
}

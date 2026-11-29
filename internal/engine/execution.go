//go:build darwin || linux

package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

var Admin = Principal{
	Name:   "local-admin",
	Admin:  true,
	Grants: ClientGrants{AllowPTY: true, AllowedNodes: []string{"*"}, AllowRemoteIngress: false},
}

func mergeEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		k, _, _ := strings.Cut(entry, "=")
		if _, overridden := extra[k]; !overridden {
			out = append(out, entry)
		}
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+extra[k])
	}
	return out
}

func decodeInitialStdin(s Spec) ([]byte, error) {
	if s.StdinBase64 != "" {
		b, err := base64.StdEncoding.DecodeString(s.StdinBase64)
		if err != nil {
			return nil, errors.New("stdin_base64 不是有效的 Base64 编码")
		}
		return b, nil
	}
	if s.Stdin != "" {
		return []byte(s.Stdin), nil
	}
	return nil, nil
}

func resolve(p Principal, w Workspace, s Spec) (Spec, error) {
	if s.Persistent && s.Mode == "" {
		s.Mode = "pty"
	}
	if s.Mode == "" {
		s.Mode = "exec"
	}
	if !slices.Contains([]string{"exec", "stream", "pty"}, s.Mode) {
		return s, errors.New("执行模式须为 exec、stream 或 pty")
	}
	if s.Persistent {
		if !w.Shell {
			return s, errors.New("持久化会话需要该工作区开启完整 Shell 权限")
		}
		if s.Command == "" && len(s.Argv) == 0 {
			s.Command = UserShell()
		}
	} else {
		if (s.Command == "") == (len(s.Argv) == 0) {
			return s, errors.New("请在 Shell 命令 (command) 与程序参数 (argv) 之间选择一种")
		}
	}
	if s.Mode == "pty" && !p.CanUsePTY(w) {
		return s, ErrDenied
	}
	size := len(s.Command)
	for _, arg := range s.Argv {
		size += len(arg)
	}
	if size > 131072 || len(s.Argv) > 512 {
		return s, errors.New("命令或参数长度超过上限")
	}
	if len(s.Env) > 64 {
		return s, errors.New("自定义环境变量数量超过上限")
	}
	envSize := 0
	for k, v := range s.Env {
		if !validEnvKey.MatchString(k) || strings.ContainsRune(v, 0) {
			return s, errors.New("环境变量名称或内容无效")
		}
		envSize += len(k) + len(v)
	}
	if envSize > 65536 {
		return s, errors.New("自定义环境变量总长度超过上限")
	}
	if !s.Persistent {
		if s.Command != "" && !w.Shell {
			return s, errors.New("此工作区未启用完整 Shell，请使用允许列表中的程序 argv 或在工作区开启 Shell")
		}
		if len(s.Argv) > 0 && !w.Shell && !slices.Contains(w.Programs, s.Argv[0]) {
			return s, errors.New("此程序不在工作区允许列表中")
		}
	}
	if _, err := decodeInitialStdin(s); err != nil {
		return s, err
	}
	if s.TimeoutS < 0 {
		return s, errors.New("超时秒数不能为负数（传 0 表示不限时）")
	}
	if s.Persistent || s.NoTimeout {
		s.NoTimeout = true
		s.TimeoutS = 0
	} else if s.TimeoutS == 0 {
		s.TimeoutS = 600
	}
	if s.Cols == 0 {
		s.Cols = 120
	}
	if s.Rows == 0 {
		s.Rows = 36
	}
	s.Cols = min(max(s.Cols, 20), 500)
	s.Rows = min(max(s.Rows, 5), 250)

	target := s.Cwd
	if target == "" {
		target = "."
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(w.Root, target)
	}
	real, err := filepath.EvalSymlinks(target)
	if err != nil {
		return s, err
	}
	rel, err := filepath.Rel(w.Root, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return s, errors.New("初始工作目录超出授权工作区范围")
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return s, errors.New("工作目录不存在")
	}
	s.Cwd = real
	return s, nil
}

// controlSocketPath returns a short (< 64 bytes) private Unix domain socket path
// to stay safely below macOS's 104-byte sockaddr_un.sun_path kernel limit.
func (s *Store) controlSocketPath(id string) (string, error) {
	sum := sha256.Sum256([]byte(s.Dir))
	sockDir := fmt.Sprintf("/tmp/qr-%d-%s", os.Getuid(), hex.EncodeToString(sum[:4]))
	if err := os.MkdirAll(sockDir, 0700); err != nil {
		return "", err
	}
	_ = os.Chmod(sockDir, 0700)
	shortID := id
	if len(shortID) > 16 {
		shortID = shortID[:16]
	}
	return filepath.Join(sockDir, shortID+".s"), nil
}

func (s *Store) Start(p Principal, spec Spec) (Job, error) {
	if spec.Workspace == "" && !p.Admin {
		spec.Workspace = p.Workspace
	}
	w, err := s.Workspace(p, spec.Workspace)
	if err != nil {
		return Job{}, err
	}
	spec, err = resolve(p, w, spec)
	if err != nil {
		return Job{}, err
	}
	if err = s.Sweep(); err != nil {
		return Job{}, err
	}
	id, err := Random(16)
	if err != nil {
		return Job{}, err
	}
	// Strip potentially large inline stdin from persisted JSON metadata after copying to temp file if needed
	initStdin, _ := decodeInitialStdin(spec)
	specForDB := spec
	specForDB.Stdin = ""
	specForDB.StdinBase64 = ""
	if len(initStdin) > 0 {
		stdinPath := filepath.Join(s.Dir, "run", id+".stdin")
		if err = privateFile(stdinPath, initStdin); err != nil {
			return Job{}, err
		}
	}

	raw, err := json.Marshal(specForDB)
	if err != nil {
		return Job{}, err
	}
	now := time.Now().UnixMilli()
	tx, err := s.DB.Begin()
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	if !p.Admin {
		var count int
		if err = tx.QueryRow("SELECT count(*) FROM clients WHERE name=? AND workspace=? AND revoked=0", p.Name, spec.Workspace).Scan(&count); err != nil {
			return Job{}, err
		}
		if count != 1 {
			return Job{}, ErrDenied
		}
	}
	res, err := tx.Exec(
		`INSERT INTO jobs(id,workspace,actor,spec,mode,persistent,cwd,cols,rows,state,created,updated)
		 SELECT ?,?,?,?,?,?,?,?,?,'starting',?,?
		 WHERE (SELECT count(*) FROM jobs WHERE state IN ('starting','running'))<?`,
		id, spec.Workspace, p.Name, string(raw), spec.Mode, spec.Persistent, spec.Cwd, int(spec.Cols), int(spec.Rows), now, now, MaxActive,
	)
	if err != nil {
		return Job{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
		return Job{}, ErrCapacity
	}
	action := "job.start"
	if spec.Persistent {
		action = "session.open"
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", now, p.Name, action, id); err != nil {
		return Job{}, err
	}
	if err = tx.Commit(); err != nil {
		return Job{}, err
	}

	sockPath, _ := s.controlSocketPath(id)
	exe, err := os.Executable()
	inTestBinary := err != nil || strings.HasSuffix(exe, ".test")
	if inTestBinary {
		go func() { _ = s.Worker(id) }()
	} else {
		cmd := exec.Command(exe, "worker", "--home", s.Dir, id)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Env = cleanEnv()
		err = cmd.Start()
		if err == nil {
			go func() { _ = cmd.Wait() }()
		} else {
			_ = s.finish(id, "failed", nil, "", "无法启动任务监督进程："+err.Error(), false)
			return Job{}, err
		}
	}

	// Wait briefly until control socket is ready or short command already completed
	for range 30 {
		if sockPath != "" {
			if _, stErr := os.Stat(sockPath); stErr == nil {
				break
			}
		}
		cur, jErr := s.Job(p, id)
		if jErr == nil && cur.State != "starting" {
			break
		}
		time.Sleep(12 * time.Millisecond)
	}
	return s.Job(p, id)
}

func (s *Store) finish(id, state string, code *int, sigName, detail string, truncated bool) error {
	_, err := s.DB.Exec(
		"UPDATE jobs SET state=?,exit_code=?,signal=?,error=?,truncated=?,updated=? WHERE id=? AND state IN ('starting','running')",
		state, code, sigName, detail, truncated, time.Now().UnixMilli(), id,
	)
	return err
}

func signalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGQUIT:
		return "SIGQUIT"
	case syscall.SIGTSTP:
		return "SIGTSTP"
	case syscall.SIGCONT:
		return "SIGCONT"
	default:
		return fmt.Sprintf("SIG(%d)", int(sig))
	}
}

func parseSignal(name string) (syscall.Signal, bool) {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "INT", "SIGINT":
		return syscall.SIGINT, true
	case "TSTP", "SIGTSTP":
		return syscall.SIGTSTP, true
	case "CONT", "SIGCONT":
		return syscall.SIGCONT, true
	case "TERM", "SIGTERM":
		return syscall.SIGTERM, true
	case "KILL", "SIGKILL":
		return syscall.SIGKILL, true
	case "HUP", "SIGHUP":
		return syscall.SIGHUP, true
	case "QUIT", "SIGQUIT":
		return syscall.SIGQUIT, true
	default:
		return 0, false
	}
}

func preparePersistentShellRC(rcDir, shellPath string) (args []string, extraEnv map[string]string, err error) {
	if err = os.MkdirAll(rcDir, 0700); err != nil {
		return nil, nil, err
	}
	base := filepath.Base(shellPath)
	switch base {
	case "zsh":
		zshenv := "[[ -f \"$HOME/.zshenv\" ]] && source \"$HOME/.zshenv\"\n"
		zprofile := "[[ -f \"$HOME/.zprofile\" ]] && source \"$HOME/.zprofile\"\n"
		zshrc := `export ZDOTDIR="$HOME"
unsetopt PROMPT_SP
[[ -f "$HOME/.zshrc" ]] && source "$HOME/.zshrc"
unsetopt PROMPT_SP
__qr_precmd() {
  local ec=$?
  printf '\033]133;D;%d;%s\007' "$ec" "$PWD"
}
typeset -ga precmd_functions
if (( ! ${precmd_functions[(I)__qr_precmd]} )); then
  precmd_functions+=(__qr_precmd)
fi
`
		if err = os.WriteFile(filepath.Join(rcDir, ".zshenv"), []byte(zshenv), 0600); err != nil {
			return nil, nil, err
		}
		if err = os.WriteFile(filepath.Join(rcDir, ".zprofile"), []byte(zprofile), 0600); err != nil {
			return nil, nil, err
		}
		if err = os.WriteFile(filepath.Join(rcDir, ".zshrc"), []byte(zshrc), 0600); err != nil {
			return nil, nil, err
		}
		return []string{"-il"}, map[string]string{
			"ZDOTDIR":                rcDir,
			"SHELL_SESSIONS_DISABLE": "1",
		}, nil
	case "bash":
		rcFile := filepath.Join(rcDir, "bashrc")
		bashrc := `[[ -f /etc/profile ]] && source /etc/profile
if [[ -f "$HOME/.bash_profile" ]]; then
  source "$HOME/.bash_profile"
elif [[ -f "$HOME/.bashrc" ]]; then
  source "$HOME/.bashrc"
fi
__qr_pc() {
  local ec=$?
  printf '\033]133;D;%d;%s\007' "$ec" "$PWD"
}
PROMPT_COMMAND="__qr_pc${PROMPT_COMMAND:+;$PROMPT_COMMAND}"
`
		if err = os.WriteFile(rcFile, []byte(bashrc), 0600); err != nil {
			return nil, nil, err
		}
		return []string{"--rcfile", rcFile, "-i"}, map[string]string{
			"SHELL_SESSIONS_DISABLE": "1",
		}, nil
	default:
		return []string{"-i"}, nil, nil
	}
}

func (s *Store) Worker(id string) error {
	stdinTmpPath := filepath.Join(s.Dir, "run", id+".stdin")
	initStdin, _ := os.ReadFile(stdinTmpPath)
	_ = os.Remove(stdinTmpPath)

	j, err := s.Job(Admin, id)
	if err != nil {
		return err
	}
	if j.State != "starting" {
		return errors.New("任务不处于启动状态")
	}
	if j.CancelRequested {
		return s.finish(id, "cancelled", nil, "", "执行前已取消", false)
	}

	f, err := os.OpenFile(s.FrameLogPath(id), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return s.finish(id, "failed", nil, "", err.Error(), false)
	}
	defer f.Close()

	fw := newFramedWriter(f, nil)
	envBase := mergeEnv(LoginEnv(), j.Spec.Env)

	var (
		cmd         *exec.Cmd
		ptyMaster   *os.File
		ptySlave    *os.File
		stdinWriter io.WriteCloser
		stdoutPipe  io.ReadCloser
		stderrPipe  io.ReadCloser
		rcDir       string
	)
	defer func() {
		if rcDir != "" {
			_ = os.RemoveAll(rcDir)
		}
		if ptyMaster != nil {
			_ = ptyMaster.Close()
		}
		if stdinWriter != nil {
			_ = stdinWriter.Close()
		}
	}()

	onPromptMark := func(exitCode int, cwd string) {
		now := time.Now().UnixMilli()
		if cwd != "" {
			_, _ = s.DB.Exec("UPDATE jobs SET last_exit=?,cwd=?,cmd_seq=cmd_seq+1,updated=? WHERE id=?", exitCode, cwd, now, id)
		} else {
			_, _ = s.DB.Exec("UPDATE jobs SET last_exit=?,cmd_seq=cmd_seq+1,updated=? WHERE id=?", exitCode, now, id)
		}
	}

	if j.Mode == "pty" {
		ptyMaster, ptySlave, err = openPTY(j.Spec.Cols, j.Spec.Rows)
		if err != nil {
			return s.finish(id, "failed", nil, "", "创建伪终端 PTY 失败："+err.Error(), false)
		}
		if j.Persistent {
			sh := UserShell()
			rcDir = filepath.Join(s.Dir, "run", "rc-"+id)
			shArgs, rcEnv, rcErr := preparePersistentShellRC(rcDir, sh)
			if rcErr != nil {
				_ = ptySlave.Close()
				return s.finish(id, "failed", nil, "", rcErr.Error(), false)
			}
			cmd = exec.Command(sh, shArgs...)
			envBase = mergeEnv(envBase, rcEnv)
		} else if j.Spec.Command != "" {
			cmd = exec.Command(UserShell(), "-lc", j.Spec.Command)
		} else {
			prog, e := lookupExecutableInEnv(j.Spec.Argv[0], envBase)
			if e != nil {
				_ = ptySlave.Close()
				return s.finish(id, "failed", nil, "", e.Error(), false)
			}
			cmd = exec.Command(prog, j.Spec.Argv[1:]...)
		}
		envBase = mergeEnv(envBase, map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor"})
		cmd.Dir = j.Spec.Cwd
		cmd.Env = envBase
		cmd.Stdin = ptySlave
		cmd.Stdout = ptySlave
		cmd.Stderr = ptySlave
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	} else {
		// "exec" or "stream" mode: separate stdout & stderr pipes
		if j.Persistent {
			cmd = exec.Command(UserShell(), "-l")
		} else if j.Spec.Command != "" {
			cmd = exec.Command(UserShell(), "-lc", j.Spec.Command)
		} else {
			prog, e := lookupExecutableInEnv(j.Spec.Argv[0], envBase)
			if e != nil {
				return s.finish(id, "failed", nil, "", e.Error(), false)
			}
			cmd = exec.Command(prog, j.Spec.Argv[1:]...)
		}
		cmd.Dir = j.Spec.Cwd
		cmd.Env = envBase
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

		var e1, e2 error
		stdoutPipe, e1 = cmd.StdoutPipe()
		stderrPipe, e2 = cmd.StderrPipe()
		if e1 != nil || e2 != nil {
			return s.finish(id, "failed", nil, "", "创建标准输出管道失败", false)
		}
		if j.Mode == "stream" || j.Persistent || len(initStdin) > 0 {
			stdinWriter, err = cmd.StdinPipe()
			if err != nil {
				return s.finish(id, "failed", nil, "", "创建标准输入管道失败："+err.Error(), false)
			}
		} else {
			cmd.Stdin = nil
		}
	}

	// Bind Unix control socket BEFORE starting child so callers never miss early writes/signals
	sockPath, sockErr := s.controlSocketPath(id)
	var sockLn net.Listener
	var stdinMu sync.Mutex
	stdinClosed := false
	if sockErr == nil {
		_ = os.Remove(sockPath)
		sockLn, sockErr = net.Listen("unix", sockPath)
		if sockErr == nil {
			_ = os.Chmod(sockPath, 0600)
			defer func() {
				_ = sockLn.Close()
				_ = os.Remove(sockPath)
			}()
		}
	}

	if err = cmd.Start(); err != nil {
		if ptySlave != nil {
			_ = ptySlave.Close()
		}
		return s.finish(id, "failed", nil, "", err.Error(), false)
	}
	if ptySlave != nil {
		_ = ptySlave.Close()
	}

	result, err := s.DB.Exec(
		"UPDATE jobs SET state='running',pid=?,updated=? WHERE id=? AND state='starting' AND cancel_requested=0",
		cmd.Process.Pid, time.Now().UnixMilli(), id,
	)
	if err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return s.finish(id, "cancelled", nil, "", "执行前已取消", false)
	}

	// Serve live stdin / signal / resize over private Unix control socket
	if sockLn != nil {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /write", func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20))
			closeEOF := r.URL.Query().Get("eof") == "1"
			stdinMu.Lock()
			defer stdinMu.Unlock()
			var wErr error
			if ptyMaster != nil {
				if len(data) > 0 {
					_, wErr = ptyMaster.Write(data)
				}
				if closeEOF && wErr == nil {
					_, wErr = ptyMaster.Write([]byte{0x04}) // Ctrl+D (VEOF)
				}
			} else if stdinWriter != nil && !stdinClosed {
				if len(data) > 0 {
					_, wErr = stdinWriter.Write(data)
				}
				if closeEOF {
					_ = stdinWriter.Close()
					stdinClosed = true
				}
			} else if len(data) > 0 {
				wErr = errors.New("当前任务标准输入已关闭")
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
			if sigUpper == "EOF" {
				stdinMu.Lock()
				if ptyMaster != nil {
					_, _ = ptyMaster.Write([]byte{0x04})
				} else if stdinWriter != nil && !stdinClosed {
					_ = stdinWriter.Close()
					stdinClosed = true
				}
				stdinMu.Unlock()
				w.WriteHeader(200)
				return
			}
			sig, ok := parseSignal(sigUpper)
			if !ok {
				http.Error(w, "不支持的信号："+req.Signal, 400)
				return
			}
			if ptyMaster != nil {
				// For interactive PTY sessions, deliver VINTR / VSUSP via terminal line discipline
				// or signal the foreground process group directly.
				if j.Persistent && sig == syscall.SIGINT {
					if fg, e := ptyForegroundPgrp(ptyMaster); e == nil && fg > 0 && fg != cmd.Process.Pid {
						_ = syscall.Kill(-fg, syscall.SIGINT)
					} else {
						stdinMu.Lock()
						_, _ = ptyMaster.Write([]byte{0x03})
						stdinMu.Unlock()
					}
					w.WriteHeader(200)
					return
				}
				if j.Persistent && sig == syscall.SIGTSTP {
					if fg, e := ptyForegroundPgrp(ptyMaster); e == nil && fg > 0 && fg != cmd.Process.Pid {
						_ = syscall.Kill(-fg, syscall.SIGTSTP)
					} else {
						stdinMu.Lock()
						_, _ = ptyMaster.Write([]byte{0x1a})
						stdinMu.Unlock()
					}
					w.WriteHeader(200)
					return
				}
				if fg, e := ptyForegroundPgrp(ptyMaster); e == nil && fg > 0 && sig == syscall.SIGCONT {
					_ = syscall.Kill(-fg, syscall.SIGCONT)
				}
			}
			_ = syscall.Kill(-cmd.Process.Pid, sig)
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
			if ptyMaster != nil {
				if e := resizePTY(ptyMaster, req.Cols, req.Rows); e != nil {
					http.Error(w, e.Error(), 400)
					return
				}
			}
			_, _ = s.DB.Exec("UPDATE jobs SET cols=?,rows=?,updated=? WHERE id=?", int(req.Cols), int(req.Rows), time.Now().UnixMilli(), id)
			w.WriteHeader(200)
		})
		ctrlSrv := &http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second}
		go func() { _ = ctrlSrv.Serve(sockLn) }()
		defer ctrlSrv.Close()
	}

	// Feed initial stdin if provided
	if len(initStdin) > 0 {
		go func() {
			stdinMu.Lock()
			defer stdinMu.Unlock()
			if ptyMaster != nil {
				_, _ = ptyMaster.Write(initStdin)
				if j.Spec.StdinEOF {
					_, _ = ptyMaster.Write([]byte{0x04})
				}
			} else if stdinWriter != nil && !stdinClosed {
				_, _ = stdinWriter.Write(initStdin)
				if j.Mode == "exec" || j.Spec.StdinEOF {
					_ = stdinWriter.Close()
					stdinClosed = true
				}
			}
		}()
	}

	// Copy output streams losslessly
	var ioWG sync.WaitGroup
	if ptyMaster != nil {
		ioWG.Add(1)
		go func() {
			defer ioWG.Done()
			var dst io.Writer = fw.streamAdapter(StreamPTY)
			if j.Persistent {
				dst = &osc133Filter{dst: dst, onMark: onPromptMark}
			}
			buf := make([]byte, 32768)
			for {
				nr, rErr := ptyMaster.Read(buf)
				if nr > 0 {
					_, _ = dst.Write(buf[:nr])
				}
				if rErr != nil {
					break
				}
			}
		}()
	} else {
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
	}

	done := make(chan error, 1)
	go func() {
		// For pipe mode, wait for stdout/stderr EOF before cmd.Wait closes descriptors
		if ptyMaster == nil {
			ioWG.Wait()
		}
		wErr := cmd.Wait()
		if ptyMaster != nil {
			_ = ptyMaster.Close()
			ioWG.Wait()
		}
		done <- wErr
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

waitLoop:
	for {
		select {
		case runErr = <-done:
			break waitLoop
		case <-timeoutCh:
			state = "timed_out"
			detail = "执行超时"
			runErr = terminate(cmd.Process.Pid, done)
			break waitLoop
		case <-tick.C:
			current, e := s.Job(Admin, id)
			if e != nil || current.CancelRequested || current.State != "running" {
				state = "cancelled"
				detail = "任务已取消"
				runErr = terminate(cmd.Process.Pid, done)
				break waitLoop
			}
			if time.Since(heartbeat) >= time.Second {
				if _, e = s.DB.Exec("UPDATE jobs SET updated=? WHERE id=? AND state='running'", time.Now().UnixMilli(), id); e != nil {
					state = "failed"
					detail = "任务心跳更新失败"
					runErr = terminate(cmd.Process.Pid, done)
					break waitLoop
				}
				heartbeat = time.Now()
			}
		}
	}

	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)

	var code *int
	var sigStr string
	if cmd.ProcessState != nil {
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			sigStr = signalName(ws.Signal())
			c := 128 + int(ws.Signal())
			code = &c
		} else {
			c := cmd.ProcessState.ExitCode()
			code = &c
		}
	}
	if state == "succeeded" && runErr != nil {
		state = "failed"
		detail = runErr.Error()
	}
	_ = f.Sync()
	fw.mu.Lock()
	truncated := fw.truncated
	fw.mu.Unlock()
	return s.finish(id, state, code, sigStr, detail, truncated)
}

func terminate(pid int, done <-chan error) error {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	t := time.NewTimer(2 * time.Second)
	defer t.Stop()
	select {
	case err := <-done:
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		return err
	case <-t.C:
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		return <-done
	}
}

func (s *Store) controlClient(id string) (*http.Client, error) {
	sockPath, err := s.controlSocketPath(id)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(sockPath); err != nil {
		return nil, errors.New("进程控制通道已关闭（任务可能已结束）")
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", sockPath)
		},
	}
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}, nil
}

func (s *Store) WriteInput(ctx context.Context, p Principal, id string, data []byte, eof bool) error {
	j, err := s.Job(p, id)
	if err != nil {
		return err
	}
	if !j.Active() {
		return errors.New("进程已结束，无法写入标准输入")
	}
	hc, err := s.controlClient(id)
	if err != nil {
		return err
	}
	defer hc.CloseIdleConnections()
	u := "http://unix/write"
	if eof {
		u += "?eof=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return errors.New(strings.TrimSpace(string(b)))
	}
	return nil
}

func (s *Store) SendSignal(ctx context.Context, p Principal, id, sig string) (Job, error) {
	j, err := s.Job(p, id)
	if err != nil {
		return Job{}, err
	}
	if !j.Active() {
		return j, nil
	}
	sigUpper := strings.ToUpper(strings.TrimSpace(sig))
	if hc, cErr := s.controlClient(id); cErr == nil {
		defer hc.CloseIdleConnections()
		body, _ := json.Marshal(map[string]string{"signal": sigUpper})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/signal", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if resp, rErr := hc.Do(req); rErr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				return j, fmt.Errorf("发送信号 %s 失败", sigUpper)
			}
			// Give OS signal delivery a moment to settle
			time.Sleep(40 * time.Millisecond)
			return s.Job(p, id)
		}
	}
	if sigUpper == "SIGTERM" || sigUpper == "SIGKILL" || sigUpper == "TERM" || sigUpper == "KILL" {
		return s.Cancel(p, id)
	}
	return j, errors.New("进程控制通道尚未就绪或已关闭")
}

func (s *Store) ResizeSession(ctx context.Context, p Principal, id string, cols, rows uint16) (Job, error) {
	j, err := s.Job(p, id)
	if err != nil {
		return Job{}, err
	}
	if !j.Active() {
		return j, errors.New("会话已结束")
	}
	hc, err := s.controlClient(id)
	if err != nil {
		return j, err
	}
	defer hc.CloseIdleConnections()
	body, _ := json.Marshal(map[string]uint16{"cols": cols, "rows": rows})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/resize", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return j, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return j, errors.New(strings.TrimSpace(string(b)))
	}
	return s.Job(p, id)
}

func (s *Store) Wait(ctx context.Context, p Principal, id string, waitMs int) (Job, error) {
	if waitMs <= 0 {
		waitMs = 20000
	}
	waitMs = min(waitMs, 25000)
	timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
	defer timer.Stop()
	tick := time.NewTicker(35 * time.Millisecond)
	defer tick.Stop()
	for {
		j, err := s.Job(p, id)
		if err != nil || !j.Active() {
			return j, err
		}
		select {
		case <-ctx.Done():
			return j, ctx.Err()
		case <-timer.C:
			return j, nil
		case <-tick.C:
		}
	}
}

func (s *Store) WaitOutput(ctx context.Context, p Principal, id string, cursor int64, waitMs int, maxBytes int, streamFilter string) (Job, StreamSlice, error) {
	j, sl, err := s.ReadJobStream(p, id, cursor, maxBytes, streamFilter)
	if err != nil || waitMs <= 0 || !j.Active() || (cursor >= 0 && sl.NextCursor > cursor) {
		return j, sl, err
	}
	waitMs = min(waitMs, 25000)
	timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
	defer timer.Stop()
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return s.ReadJobStream(p, id, cursor, maxBytes, streamFilter)
		case <-timer.C:
			return s.ReadJobStream(p, id, cursor, maxBytes, streamFilter)
		case <-tick.C:
			j, sl, err = s.ReadJobStream(p, id, cursor, maxBytes, streamFilter)
			if err != nil || !j.Active() || (cursor >= 0 && sl.NextCursor > cursor) {
				return j, sl, err
			}
		}
	}
}

func (s *Store) SessionOpen(ctx context.Context, p Principal, spec Spec) (Job, StreamSlice, error) {
	spec.Persistent = true
	if spec.Mode == "" {
		spec.Mode = "pty"
	}
	j, err := s.Start(p, spec)
	if err != nil {
		return Job{}, StreamSlice{}, err
	}
	// In PTY mode, wait up to 1200ms for login shell precmd (OSC 133) so prompt is ready
	if j.Mode == "pty" {
		deadline := time.Now().Add(1200 * time.Millisecond)
		for time.Now().Before(deadline) {
			cur, e := s.Job(p, j.ID)
			if e != nil || !cur.Active() || cur.CmdSeq >= 1 {
				j = cur
				break
			}
			select {
			case <-ctx.Done():
				break
			case <-time.After(25 * time.Millisecond):
			}
		}
	}
	j, sl, err := s.ReadJobStream(p, j.ID, 0, 65536, "all")
	return j, sl, err
}

func (s *Store) SessionExec(ctx context.Context, p Principal, id, command string, waitMs int) (Job, StreamSlice, error) {
	j, err := s.Job(p, id)
	if err != nil {
		return Job{}, StreamSlice{}, err
	}
	if !j.Active() {
		return j, StreamSlice{}, errors.New("会话已退出")
	}
	_, curSlice, _ := s.ReadJobStream(p, id, 0, 1, "all")
	startCursor := curSlice.TotalSize
	prevSeq := j.CmdSeq

	payload := command
	if !strings.HasSuffix(payload, "\n") {
		payload += "\n"
	}
	if j.Persistent && j.Mode != "pty" {
		// For non-PTY persistent shell, append OSC 133 completion marker on stdout
		payload += "printf '\\033]133;D;%d;%s\\007' \"$?\" \"$PWD\"\n"
	}
	if err := s.WriteInput(ctx, p, id, []byte(payload), false); err != nil {
		return j, StreamSlice{}, err
	}
	if waitMs <= 0 {
		waitMs = 20000
	}
	waitMs = min(waitMs, 25000)
	timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
	defer timer.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return s.ReadJobStream(p, id, startCursor, 256<<10, "all")
		case <-timer.C:
			return s.ReadJobStream(p, id, startCursor, 256<<10, "all")
		case <-tick.C:
			cur, e := s.Job(p, id)
			if e != nil {
				return Job{}, StreamSlice{}, e
			}
			if !cur.Active() || (cur.Persistent && cur.CmdSeq > prevSeq) {
				// Allow trailing pipe flush (10ms)
				time.Sleep(10 * time.Millisecond)
				return s.ReadJobStream(p, id, startCursor, 256<<10, "all")
			}
		}
	}
}

//go:build darwin || linux

package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var Admin = Principal{
	Name:   "local-admin",
	Admin:  true,
	Grants: ClientGrants{AllowPTY: true, AllowedNodes: []string{"*"}, AllowRemoteIngress: false},
}

type workerEventState struct {
	fw       *framedWriter
	cmdSeq   atomic.Int64
	finished atomic.Bool
	broker   *StreamBroker
}

func (ws *workerEventState) registerWaitHandler(mux *http.ServeMux, id string) {
	mux.HandleFunc("GET /wait-event", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		cursor, errCur := strconv.ParseInt(q.Get("cursor"), 10, 64)
		if errCur != nil {
			cursor = -1
		}
		seq, errSeq := strconv.ParseInt(q.Get("seq"), 10, 64)
		if errSeq != nil {
			seq = -1
		}
		onlyDone := q.Get("only_done") == "1"

		satisfied := func() bool {
			if ws.finished.Load() {
				return true
			}
			if onlyDone {
				return false
			}
			if cursor >= 0 && ws.fw != nil && ws.fw.Size() > cursor {
				return true
			}
			if seq >= 0 && ws.cmdSeq.Load() > seq {
				return true
			}
			return false
		}

		for {
			if satisfied() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			}
			ch := ws.broker.Subscribe(id)
			if satisfied() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			}
			select {
			case <-ch:
				continue
			case <-r.Context().Done():
				w.WriteHeader(200)
				return
			}
		}
	})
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

func validateCommonSpec(p Principal, w Workspace, s Spec, isRemote bool) (Spec, error) {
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
		if s.Command == "" && len(s.Argv) == 0 {
			if isRemote {
				s.Command = ""
			} else {
				s.Command = UserShell()
			}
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
	return s, nil
}

func resolve(p Principal, w Workspace, s Spec) (Spec, error) {
	var err error
	s, err = validateCommonSpec(p, w, s, false)
	if err != nil {
		return s, err
	}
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

func resolveRemoteSSH(p Principal, w Workspace, n Node, s Spec) (Spec, error) {
	var err error
	s, err = validateCommonSpec(p, w, s, true)
	if err != nil {
		return s, err
	}
	if strings.ContainsRune(s.Cwd, 0) {
		return s, errors.New("工作目录参数无效")
	}
	if strings.TrimSpace(s.Cwd) == "" {
		if n.DefaultCwd != "" {
			s.Cwd = n.DefaultCwd
		} else {
			s.Cwd = "~"
		}
	}
	return s, nil
}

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

func normalizeRequestID(raw string) (string, error) {
	reqID := strings.TrimSpace(raw)
	if reqID == "" {
		return "", nil
	}
	if len(reqID) > 128 {
		return "", errors.New("request_id 长度不能超过 128 字符")
	}
	for _, r := range reqID {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("request_id 包含无效控制字符")
		}
	}
	return reqID, nil
}

func (s *Store) Start(p Principal, spec Spec) (Job, error) {
	j, _, err := s.StartWithIdempotency(p, spec)
	return j, err
}

func (s *Store) StartWithIdempotency(p Principal, spec Spec) (_ Job, _ bool, retErr error) {
	effect := EffectNone
	defer func() { retErr = WithEffect(retErr, effect) }()
	reqID, err := normalizeRequestID(spec.RequestID)
	if err != nil {
		return Job{}, false, err
	}
	spec.RequestID = reqID

	targetNode := strings.TrimSpace(spec.Node)
	if targetNode == "" {
		targetNode = "local"
	}
	spec.Node = targetNode
	if !p.AllowsNode(targetNode) {
		return Job{}, false, ErrDenied
	}

	if spec.Workspace == "" && !p.Admin {
		spec.Workspace = p.Workspace
	}
	// Bind the caller's launch intent, not the response wait/cursor, before
	// resolving mutable filesystem defaults. Legacy keys cannot prove equality.
	var fingerprint string
	if reqID != "" {
		raw, e := json.Marshal(spec)
		if e != nil {
			return Job{}, false, e
		}
		fingerprint = fmt.Sprintf("%x", sha256.Sum256(raw))
		var existingID, old string
		qErr := s.DB.QueryRow("SELECT job_id,fingerprint FROM idempotency_keys WHERE actor=? AND request_id=?", p.Name, reqID).Scan(&existingID, &old)
		if qErr == nil {
			if old != fingerprint {
				return Job{}, false, errors.New("request_id reused with different or unverifiable launch intent; inspect existing job")
			}
			existingJob, jErr := s.Job(p, existingID)
			effect = EffectUnknown
			return existingJob, true, jErr
		}
		if !errors.Is(qErr, sql.ErrNoRows) {
			return Job{}, false, qErr
		}
	}

	var dbWorkspace string
	if targetNode == "local" {
		if spec.Workspace == "" && !p.Admin {
			spec.Workspace = p.Workspace
		}
		w, wErr := s.Workspace(p, spec.Workspace)
		if wErr != nil {
			return Job{}, false, wErr
		}
		spec, err = resolve(p, w, spec)
		if err != nil {
			return Job{}, false, err
		}
		dbWorkspace = spec.Workspace
	} else {
		n, nErr := s.Node(targetNode)
		if nErr != nil {
			return Job{}, false, nErr
		}
		if !n.IsNativeSSH() {
			return Job{}, false, errors.New("该节点为网关代理模式，请通过网关通道调度")
		}
		var effectiveWs Workspace
		if p.Admin {
			effectiveWs = Workspace{Name: "remote", Root: n.DefaultCwd}
			dbWorkspace = InternalSSHWorkspace
			if spec.Workspace == "" || spec.Workspace == InternalSSHWorkspace {
				spec.Workspace = "remote"
			}
		} else {
			w, wErr := s.Workspace(p, p.Workspace)
			if wErr != nil {
				return Job{}, false, wErr
			}
			effectiveWs = w
			dbWorkspace = w.Name
			spec.Workspace = w.Name
		}
		spec, err = resolveRemoteSSH(p, effectiveWs, n, spec)
		if err != nil {
			return Job{}, false, err
		}
	}

	if err = s.Sweep(); err != nil {
		return Job{}, false, err
	}
	id, err := Random(16)
	if err != nil {
		return Job{}, false, err
	}
	initStdin, _ := decodeInitialStdin(spec)
	specForDB := spec
	specForDB.Stdin = ""
	specForDB.StdinBase64 = ""
	if len(initStdin) > 0 {
		stdinPath := filepath.Join(s.Dir, "run", id+".stdin")
		if err = privateFile(stdinPath, initStdin); err != nil {
			return Job{}, false, err
		}
	}

	raw, err := json.Marshal(specForDB)
	if err != nil {
		_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
		return Job{}, false, err
	}
	now := time.Now().UnixMilli()
	tx, err := s.DB.Begin()
	if err != nil {
		_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
		return Job{}, false, err
	}
	defer tx.Rollback()

	if reqID != "" {
		var existingID, old string
		qErr := tx.QueryRow("SELECT job_id,fingerprint FROM idempotency_keys WHERE actor=? AND request_id=?", p.Name, reqID).Scan(&existingID, &old)
		if qErr == nil {
			_ = tx.Rollback()
			_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
			if old != fingerprint {
				return Job{}, false, errors.New("request_id reused with different or unverifiable launch intent; inspect existing job")
			}
			existingJob, jErr := s.Job(p, existingID)
			effect = EffectUnknown
			return existingJob, true, jErr
		}
		if !errors.Is(qErr, sql.ErrNoRows) {
			_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
			return Job{}, false, qErr
		}
	}

	if !p.Admin {
		var count int
		if err = tx.QueryRow("SELECT count(*) FROM clients WHERE name=? AND workspace=? AND revoked=0", p.Name, dbWorkspace).Scan(&count); err != nil {
			_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
			return Job{}, false, err
		}
		if count != 1 {
			_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
			return Job{}, false, ErrDenied
		}
	}
	res, err := tx.Exec(
		`INSERT INTO jobs(id,node,request_id,workspace,actor,spec,mode,persistent,cwd,cols,rows,state,created,updated,effect)
		 SELECT ?,?,?,?,?,?,?,?,?,?,?,'starting',?,?,'none'
		 WHERE (SELECT count(*) FROM jobs WHERE state IN ('starting','running'))<?`,
		id, targetNode, reqID, dbWorkspace, p.Name, string(raw), spec.Mode, spec.Persistent, spec.Cwd, int(spec.Cols), int(spec.Rows), now, now, MaxActive,
	)
	if err != nil {
		_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
		return Job{}, false, err
	}
	nRows, _ := res.RowsAffected()
	if nRows == 0 {
		_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
		return Job{}, false, ErrCapacity
	}
	if reqID != "" {
		if _, err = tx.Exec("INSERT INTO idempotency_keys(actor,request_id,job_id,created,fingerprint) VALUES(?,?,?,?,?)", p.Name, reqID, id, now, fingerprint); err != nil {
			_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
			return Job{}, false, err
		}
	}
	action := "job.start"
	if spec.Persistent {
		action = "session.open"
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", now, p.Name, action, id); err != nil {
		_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
		return Job{}, false, err
	}
	if err = tx.Commit(); err != nil {
		_ = os.Remove(filepath.Join(s.Dir, "run", id+".stdin"))
		return Job{}, false, err
	}

	sockPath, _ := s.controlSocketPath(id)
	exe, err := os.Executable()
	inTestBinary := err != nil || strings.HasSuffix(exe, ".test")
	if inTestBinary {
		effect = EffectUnknown
		go func() { _ = s.Worker(id) }()
	} else {
		cmd := exec.Command(exe, "worker", "--home", s.Dir, id)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Env = cleanEnv()
		err = cmd.Start()
		if err == nil {
			effect = EffectUnknown
			go func() { _ = cmd.Wait() }()
		} else {
			_ = s.finish(id, "failed", nil, "", "无法启动任务监督进程："+err.Error(), false)
			return Job{}, false, err
		}
	}

	for range 40 {
		if sockPath != "" {
			if _, stErr := os.Stat(sockPath); stErr == nil {
				break
			}
		}
		cur, jErr := s.Job(p, id)
		if jErr == nil && cur.State != "starting" {
			break
		}
		time.Sleep(6 * time.Millisecond)
	}
	finalJob, jErr := s.Job(p, id)
	return finalJob, false, jErr
}

func (s *Store) finish(id, state string, code *int, sigName, detail string, truncated bool) error {
	_, err := s.DB.Exec(
		"UPDATE jobs SET state=?,exit_code=?,signal=?,error=?,truncated=?,updated=? WHERE id=? AND state IN ('starting','running')",
		state, code, sigName, detail, truncated, time.Now().UnixMilli(), id,
	)
	if s.Broker != nil {
		s.Broker.Publish(id)
	}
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
__mt_precmd() {
  local ec=$?
  printf '\033]133;D;%d;%s\007' "$ec" "$PWD"
}
typeset -ga precmd_functions
if (( ! ${precmd_functions[(I)__mt_precmd]} )); then
  precmd_functions+=(__mt_precmd)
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
__mt_pc() {
  local ec=$?
  printf '\033]133;D;%d;%s\007' "$ec" "$PWD"
}
PROMPT_COMMAND="__mt_pc${PROMPT_COMMAND:+;$PROMPT_COMMAND}"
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

	broker := s.Broker
	if broker == nil {
		broker = NewStreamBroker()
	}
	ws := &workerEventState{broker: broker}
	fw := newFramedWriter(f, func() {
		broker.Publish(id)
	})
	ws.fw = fw

	sockPath, sockErr := s.controlSocketPath(id)
	var sockLn net.Listener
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
	defer func() {
		ws.finished.Store(true)
		broker.Publish(id)
	}()

	targetNode := j.Node
	if targetNode == "" {
		targetNode = "local"
	}
	if j.Node != "" && j.Node != "local" {
		n, nErr := s.Node(j.Node)
		if nErr != nil {
			return s.finish(id, "failed", nil, "", "未找到目标计算节点："+j.Node, false)
		}
		return s.workerSSH(id, j, n, initStdin, f, fw, sockLn, ws)
	}

	envBase := mergeEnv(LoginEnv(), j.Spec.Env)
	localCmd := j.Spec.Command
	if CommandUsesSudo(j.Spec) {
		if pw, ok := s.readSudoPassword("local"); ok && pw != "" {
			if sudoDir, cleanup, err := PrepareLocalSudoShim(pw); err == nil {
				defer cleanup()
				envBase = injectLocalSudoEnv(envBase, sudoDir)
				if localCmd != "" {
					localCmd = `sudo() { /usr/bin/sudo -A "$@"; }; ` + localCmd
				}
			}
		}
	}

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
		ws.cmdSeq.Add(1)
		broker.Publish(id)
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
			cmd = exec.Command(UserShell(), "-lc", localCmd)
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
		if j.Persistent {
			cmd = exec.Command(UserShell(), "-l")
		} else if j.Spec.Command != "" {
			cmd = exec.Command(UserShell(), "-lc", localCmd)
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

	var stdinMu sync.Mutex
	stdinClosed := false

	ok, markErr := s.markDispatched(id)
	if markErr != nil {
		return markErr
	}
	if !ok {
		return s.finish(id, "cancelled", nil, "", "执行前已取消", false)
	}
	if err = cmd.Start(); err != nil {
		if ptySlave != nil {
			_ = ptySlave.Close()
		}
		return s.finishBeforeStart(id, "failed", err.Error())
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
		return s.finish(id, "cancelled", nil, "", "启动后收到取消", false)
	}

	if sockLn != nil {
		mux := http.NewServeMux()
		ws.registerWaitHandler(mux, id)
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
					_, wErr = ptyMaster.Write([]byte{0x04})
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

	return s.superviseLoop(id, j, func() int { return cmd.Process.Pid }, done, func() (*int, string) {
		if cmd.ProcessState != nil {
			if wst, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && wst.Signaled() {
				sigStr := signalName(wst.Signal())
				c := 128 + int(wst.Signal())
				return &c, sigStr
			}
			c := cmd.ProcessState.ExitCode()
			return &c, ""
		}
		return nil, ""
	}, f, fw, nil)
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

func (s *Store) controlClientWithTimeout(id string, timeout time.Duration) (*http.Client, error) {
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
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

func (s *Store) controlClient(id string) (*http.Client, error) {
	return s.controlClientWithTimeout(id, 8*time.Second)
}

func (s *Store) waitWorkerEvent(ctx context.Context, id string, cursor int64, seq int64, onlyDone bool) {
	hc, err := s.controlClientWithTimeout(id, 0)
	if err != nil {
		cur, jErr := s.Job(Admin, id)
		if jErr != nil || !cur.Active() {
			return
		}
		var ch <-chan struct{}
		if s.Broker != nil {
			ch = s.Broker.Subscribe(id)
		}
		select {
		case <-ctx.Done():
		case <-ch:
		case <-time.After(15 * time.Millisecond):
		}
		return
	}
	defer hc.CloseIdleConnections()
	onlyStr := "0"
	if onlyDone {
		onlyStr = "1"
	}
	u := fmt.Sprintf("http://unix/wait-event?cursor=%d&seq=%d&only_done=%s", cursor, seq, onlyStr)
	req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if reqErr != nil {
		return
	}
	resp, doErr := hc.Do(req)
	if doErr == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return
	}
	cur, jErr := s.Job(Admin, id)
	if jErr != nil || !cur.Active() {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(15 * time.Millisecond):
	}
}

func (s *Store) WriteInput(ctx context.Context, p Principal, id string, data []byte, eof bool) (retErr error) {
	effect := EffectNone
	defer func() { retErr = WithEffect(retErr, effect) }()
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
	var connected atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}))
	req.GetBody = nil
	resp, err := hc.Do(req)
	if connected.Load() {
		effect = EffectUnknown
	}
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

func (s *Store) SendSignal(ctx context.Context, p Principal, id, sig string) (_ Job, retErr error) {
	effect := EffectNone
	defer func() { retErr = WithEffect(retErr, effect) }()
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
		var connected atomic.Bool
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}))
		req.GetBody = nil
		resp, rErr := hc.Do(req)
		if connected.Load() {
			effect = EffectUnknown
		}
		if rErr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				return j, fmt.Errorf("发送信号 %s 失败", sigUpper)
			}
			wCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
			s.waitWorkerEvent(wCtx, id, -1, -1, true)
			cancel()
			return s.Job(p, id)
		}
		if connected.Load() {
			return j, rErr
		}
	}
	if sigUpper == "SIGTERM" || sigUpper == "SIGKILL" || sigUpper == "TERM" || sigUpper == "KILL" {
		return s.Cancel(p, id)
	}
	return j, errors.New("进程控制通道尚未就绪或已关闭")
}

func (s *Store) ResizeSession(ctx context.Context, p Principal, id string, cols, rows uint16) (_ Job, retErr error) {
	effect := EffectNone
	defer func() { retErr = WithEffect(retErr, effect) }()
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
	var connected atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}))
	req.GetBody = nil
	resp, err := hc.Do(req)
	if connected.Load() {
		effect = EffectUnknown
	}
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

const (
	DefaultYieldMs = 15000
	MaxYieldMs     = 20000
)

func (s *Store) Wait(ctx context.Context, p Principal, id string, waitMs int) (Job, error) {
	if waitMs <= 0 {
		waitMs = DefaultYieldMs
	}
	waitMs = min(waitMs, MaxYieldMs)
	wCtx, cancel := context.WithTimeout(ctx, time.Duration(waitMs)*time.Millisecond)
	defer cancel()
	for {
		j, err := s.Job(p, id)
		if err != nil || !j.Active() {
			return j, err
		}
		if wCtx.Err() != nil {
			if ctx.Err() != nil {
				return j, ctx.Err()
			}
			return j, nil
		}
		s.waitWorkerEvent(wCtx, id, -1, -1, true)
	}
}

func (s *Store) WaitOutput(ctx context.Context, p Principal, id string, cursor int64, waitMs int, maxBytes int, streamFilter string) (Job, StreamSlice, error) {
	j, sl, err := s.ReadJobStream(p, id, cursor, maxBytes, streamFilter)
	if err != nil || waitMs <= 0 || !j.Active() || (cursor >= 0 && sl.NextCursor > cursor) {
		return j, sl, err
	}
	waitMs = min(waitMs, MaxYieldMs)
	wCtx, cancel := context.WithTimeout(ctx, time.Duration(waitMs)*time.Millisecond)
	defer cancel()
	for {
		if wCtx.Err() != nil {
			return s.ReadJobStream(p, id, cursor, maxBytes, streamFilter)
		}
		waitCur := sl.TotalSize
		if cursor >= 0 {
			waitCur = cursor
		}
		s.waitWorkerEvent(wCtx, id, waitCur, -1, false)
		j, sl, err = s.ReadJobStream(p, id, cursor, maxBytes, streamFilter)
		if err != nil || !j.Active() || (cursor >= 0 && sl.NextCursor > cursor) || len(sl.Merged) > 0 {
			if err == nil && j.Active() {
				sCtx, sCancel := context.WithTimeout(ctx, 25*time.Millisecond)
				s.waitWorkerEvent(sCtx, id, -1, -1, true)
				sCancel()
				j, sl, err = s.ReadJobStream(p, id, cursor, maxBytes, streamFilter)
			}
			return j, sl, err
		}
	}
}

func (s *Store) WaitExecChunk(ctx context.Context, p Principal, id string, cursor int64, waitMs int, maxBytes int, streamFilter string) (Job, StreamSlice, error) {
	if maxBytes <= 0 {
		maxBytes = 128 << 10
	}
	j, sl, err := s.ReadJobStream(p, id, cursor, maxBytes, streamFilter)
	if err != nil || waitMs <= 0 || !j.Active() || sl.More {
		return j, sl, err
	}
	waitMs = min(waitMs, MaxYieldMs)
	wCtx, cancel := context.WithTimeout(ctx, time.Duration(waitMs)*time.Millisecond)
	defer cancel()
	baseCur := sl.TotalSize
	if cursor >= 0 && cursor < baseCur {
		baseCur = cursor
	}
	threshold := baseCur + int64(maxBytes)
	for {
		if wCtx.Err() != nil {
			return s.ReadJobStream(p, id, cursor, maxBytes, streamFilter)
		}
		s.waitWorkerEvent(wCtx, id, threshold, -1, false)
		j, sl, err = s.ReadJobStream(p, id, cursor, maxBytes, streamFilter)
		if err != nil || !j.Active() || sl.More {
			return j, sl, err
		}
	}
}

func (s *Store) SessionOpen(ctx context.Context, p Principal, spec Spec) (Job, StreamSlice, error) {
	j, sl, _, err := s.SessionOpenWithIdempotency(ctx, p, spec)
	return j, sl, err
}

func (s *Store) SessionOpenWithIdempotency(ctx context.Context, p Principal, spec Spec) (Job, StreamSlice, bool, error) {
	spec.Persistent = true
	if spec.Mode == "" {
		spec.Mode = "pty"
	}
	j, reused, err := s.StartWithIdempotency(p, spec)
	if err != nil {
		return Job{}, StreamSlice{}, false, err
	}
	if !reused && j.Mode == "pty" {
		wCtx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
		for wCtx.Err() == nil {
			cur, e := s.Job(p, j.ID)
			if e != nil || !cur.Active() || cur.CmdSeq >= 1 {
				j = cur
				break
			}
			s.waitWorkerEvent(wCtx, j.ID, -1, 0, false)
		}
		cancel()
	}
	j, sl, err := s.ReadJobStream(p, j.ID, 0, 65536, "all")
	return j, sl, reused, WithEffect(err, EffectUnknown)
}

func (s *Store) SessionExec(ctx context.Context, p Principal, id, command string, waitMs int) (_ Job, _ StreamSlice, retErr error) {
	effect := EffectNone
	defer func() { retErr = WithEffect(retErr, effect) }()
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
		payload += "printf '\\033]133;D;%d;%s\\007' \"$?\" \"$PWD\"\n"
	}
	if err := s.WriteInput(ctx, p, id, []byte(payload), false); err != nil {
		return j, StreamSlice{}, err
	}
	effect = EffectUnknown
	if waitMs <= 0 {
		waitMs = DefaultYieldMs
	}
	waitMs = min(waitMs, MaxYieldMs)
	wCtx, cancel := context.WithTimeout(ctx, time.Duration(waitMs)*time.Millisecond)
	defer cancel()
	for {
		cur, e := s.Job(p, id)
		if e != nil {
			return Job{}, StreamSlice{}, e
		}
		if !cur.Active() || (cur.Persistent && cur.CmdSeq > prevSeq) {
			return s.ReadJobStream(p, id, startCursor, 256<<10, "all")
		}
		if wCtx.Err() != nil {
			cur, sl, e := s.ReadJobStream(p, id, startCursor, 256<<10, "all")
			if cur.Active() && cur.CmdSeq <= prevSeq {
				cur.LastExit = nil
			}
			return cur, sl, e
		}
		s.waitWorkerEvent(wCtx, id, -1, prevSeq, false)
	}
}

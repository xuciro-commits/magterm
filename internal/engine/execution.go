//go:build darwin || linux

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

var Admin = Principal{Name: "local-admin", Admin: true}

func cleanEnv() []string {
	home, _ := os.UserHomeDir()
	return []string{"HOME=" + home, "PATH=/opt/homebrew/bin:/usr/local/bin:/usr/local/go/bin:" + filepath.Join(home, "go/bin") + ":/usr/bin:/bin:/usr/sbin:/sbin", "LANG=en_US.UTF-8", "TERM=dumb", "NO_COLOR=1"}
}

func resolve(w Workspace, s Spec) (Spec, error) {
	if (s.Command == "") == (len(s.Argv) == 0) {
		return s, errors.New("请在 Shell 命令与程序参数之间选择一种")
	}
	size := len(s.Command)
	for _, arg := range s.Argv {
		size += len(arg)
	}
	if size > 8192 || len(s.Argv) > 256 {
		return s, errors.New("命令长度超过限制")
	}
	if s.Command != "" && !w.Shell {
		return s, errors.New("此工作区未启用 Shell 执行，请使用已授权程序及参数")
	}
	if len(s.Argv) > 0 && !slices.Contains(w.Programs, s.Argv[0]) {
		return s, errors.New("此程序不在工作区允许列表中")
	}
	if s.TimeoutS == 0 {
		s.TimeoutS = 600
	}
	if s.TimeoutS < 1 || s.TimeoutS > 7200 {
		return s, errors.New("超时须为 1–7200 秒")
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
		return s, errors.New("工作目录超出授权工作区范围")
	}
	info, err := os.Stat(real)
	if err != nil || !info.IsDir() {
		return s, errors.New("工作目录不存在")
	}
	s.Cwd = real
	return s, nil
}

func (s *Store) Start(p Principal, spec Spec) (Job, error) {
	if spec.Workspace == "" && !p.Admin {
		spec.Workspace = p.Workspace
	}
	w, err := s.Workspace(p, spec.Workspace)
	if err != nil {
		return Job{}, err
	}
	spec, err = resolve(w, spec)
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
	raw, err := json.Marshal(spec)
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
	res, err := tx.Exec("INSERT INTO jobs(id,workspace,actor,spec,state,created,updated) SELECT ?,?,?,?,'starting',?,? WHERE (SELECT count(*) FROM jobs WHERE state IN ('starting','running'))<?", id, spec.Workspace, p.Name, string(raw), now, now, MaxActive)
	if err != nil {
		return Job{}, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return Job{}, ErrCapacity
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", now, p.Name, "job.start", id); err != nil {
		return Job{}, err
	}
	if err = tx.Commit(); err != nil {
		return Job{}, err
	}
	exe, err := os.Executable()
	if err == nil {
		cmd := exec.Command(exe, "worker", "--home", s.Dir, id)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Env = cleanEnv()
		err = cmd.Start()
		if err == nil {
			go func() { _ = cmd.Wait() }()
		}
	}
	if err != nil {
		_ = s.finish(id, "failed", nil, "无法启动任务监督进程："+err.Error(), false)
		return Job{}, err
	}
	return s.Job(p, id)
}

func (s *Store) finish(id, state string, code *int, detail string, truncated bool) error {
	_, err := s.DB.Exec("UPDATE jobs SET state=?,exit_code=?,error=?,truncated=?,updated=? WHERE id=? AND state IN ('starting','running')", state, code, detail, truncated, time.Now().UnixMilli(), id)
	return err
}

type boundedWriter struct {
	mu        sync.Mutex
	file      *os.File
	size      int64
	truncated bool
}

func (w *boundedWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(b)
	keep := min(int64(n), MaxLogBytes-w.size)
	if keep > 0 {
		wrote, err := w.file.Write(b[:keep])
		w.size += int64(wrote)
		if err != nil {
			return wrote, err
		}
	}
	if int64(n) > keep {
		w.truncated = true
	}
	return n, nil
}

func executable(name string) (string, error) {
	for _, dir := range strings.Split(strings.TrimPrefix(cleanEnv()[1], "PATH="), ":") {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("在配置的 PATH 中未找到程序 %q", name)
}

func (s *Store) Worker(id string) error {
	j, err := s.Job(Admin, id)
	if err != nil {
		return err
	}
	if j.State != "starting" {
		return errors.New("任务不处于启动状态")
	}
	// A revoked client must not get a new process, even if its request was queued.
	if j.CancelRequested {
		return s.finish(id, "cancelled", nil, "执行前已取消", false)
	}
	result, err := s.DB.Exec("UPDATE jobs SET state='running',updated=? WHERE id=? AND state='starting' AND cancel_requested=0", time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n != 1 {
		return s.finish(id, "cancelled", nil, "执行前已取消", false)
	}
	f, err := os.OpenFile(s.LogPath(id), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return s.finish(id, "failed", nil, err.Error(), false)
	}
	defer f.Close()
	w := &boundedWriter{file: f}
	var cmd *exec.Cmd
	if j.Spec.Command != "" {
		cmd = exec.Command("/bin/bash", "-c", j.Spec.Command)
	} else {
		path, e := executable(j.Spec.Argv[0])
		if e != nil {
			return s.finish(id, "failed", nil, e.Error(), false)
		}
		cmd = exec.Command(path, j.Spec.Argv[1:]...)
	}
	cmd.Dir = j.Spec.Cwd
	cmd.Env = cleanEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.Stdin = nil
	cmd.WaitDelay = 2 * time.Second
	if err = cmd.Start(); err != nil {
		return s.finish(id, "failed", nil, err.Error(), false)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(time.Duration(j.Spec.TimeoutS) * time.Second)
	defer timer.Stop()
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
		case <-timer.C:
			state = "timed_out"
			detail = "执行超时"
			runErr = terminate(cmd.Process.Pid, done)
			break waitLoop
		case <-tick.C:
			current, e := s.Job(Admin, id)
			if e != nil || current.CancelRequested || current.State != "running" {
				state = "cancelled"
				detail = "任务已请求取消或监督进程状态不可用"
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
	// Normal shell completion must not leave background children managed by this job.
	// Only signal the live process group created by this supervisor, never a stored PID.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	var code *int
	if cmd.ProcessState != nil {
		c := cmd.ProcessState.ExitCode()
		code = &c
	}
	if state == "succeeded" && runErr != nil {
		state = "failed"
		detail = runErr.Error()
	}
	_ = f.Sync()
	w.mu.Lock()
	truncated := w.truncated
	w.mu.Unlock()
	return s.finish(id, state, code, detail, truncated)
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

func (s *Store) Wait(ctx context.Context, p Principal, id string, seconds int) (Job, error) {
	if seconds <= 0 {
		seconds = 20
	}
	seconds = min(seconds, 25)
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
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

var _ io.Writer = (*boundedWriter)(nil)

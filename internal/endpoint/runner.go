package endpoint

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"magterm/internal/authinit"
	"magterm/internal/ptycore"
	"magterm/internal/version"
)

const (
	DefaultYieldMs    = ptycore.DefaultYieldMs
	MaxYieldMs        = ptycore.MaxYieldMs
	MaxActiveJobs     = 32
	maxRetainedJobs   = 256
	maxJobBufferBytes = 4 << 20
)

var (
	ErrNotFound = errors.New("任务或会话不存在")
	ErrCapacity = errors.New("执行并发已达上限")
)

type JobSpec struct {
	Workspace      string            `json:"workspace,omitempty"`
	Actor          string            `json:"actor,omitempty"`
	RequestID      string            `json:"request_id,omitempty"`
	Mode           string            `json:"mode,omitempty"`
	Persistent     bool              `json:"persistent,omitempty"`
	Visible        bool              `json:"visible,omitempty"`
	PTY            bool              `json:"pty,omitempty"`
	KeepStdin      bool              `json:"keep_stdin,omitempty"`
	Cwd            string            `json:"cwd,omitempty"`
	Command        string            `json:"command,omitempty"`
	InitialCommand string            `json:"initial_command,omitempty"`
	Argv           []string          `json:"argv,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Stdin          []byte            `json:"-"`
	Cols           uint16            `json:"cols,omitempty"`
	Rows           uint16            `json:"rows,omitempty"`
	TimeoutS       int               `json:"timeout_s,omitempty"`
	Label          string            `json:"label,omitempty"`
}

type JobViewSpec struct {
	Workspace      string            `json:"workspace,omitempty"`
	RequestID      string            `json:"request_id,omitempty"`
	Mode           string            `json:"mode,omitempty"`
	Persistent     bool              `json:"persistent,omitempty"`
	Visible        bool              `json:"visible,omitempty"`
	Cwd            string            `json:"cwd,omitempty"`
	Command        string            `json:"command,omitempty"`
	InitialCommand string            `json:"initial_command,omitempty"`
	Argv           []string          `json:"argv,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	TimeoutS       int               `json:"timeout_s,omitempty"`
	Cols           uint16            `json:"cols,omitempty"`
	Rows           uint16            `json:"rows,omitempty"`
	Label          string            `json:"label,omitempty"`
}

type JobView struct {
	ID              string      `json:"id"`
	Node            string      `json:"node,omitempty"`
	RequestID       string      `json:"request_id,omitempty"`
	Actor           string      `json:"actor"`
	Spec            JobViewSpec `json:"spec"`
	Mode            string      `json:"mode"`
	Persistent      bool        `json:"persistent"`
	PID             int         `json:"pid,omitempty"`
	Cwd             string      `json:"cwd,omitempty"`
	State           string      `json:"state"`
	Effect          string      `json:"effect,omitempty"`
	ExitCode        *int        `json:"exit_code,omitempty"`
	Signal          string      `json:"signal,omitempty"`
	Cols            int         `json:"cols,omitempty"`
	Rows            int         `json:"rows,omitempty"`
	Created         int64       `json:"created"`
	Updated         int64       `json:"updated"`
	CancelRequested bool        `json:"cancel_requested"`
	Truncated       bool        `json:"truncated"`
}

type StreamChunkView struct {
	Job          JobView `json:"job"`
	Stdout       string  `json:"stdout,omitempty"`
	Stderr       string  `json:"stderr,omitempty"`
	Text         string  `json:"text,omitempty"`
	StdoutBase64 string  `json:"stdout_base64,omitempty"`
	StdoutBytes  int     `json:"stdout_bytes"`
	StderrBytes  int     `json:"stderr_bytes"`
	Cursor       int64   `json:"cursor"`
	NextCursor   int64   `json:"next_cursor"`
	Offset       int64   `json:"offset"`
	More         bool    `json:"more"`
}

type chunkBuf struct {
	mu        sync.Mutex
	chunks    [][]byte
	starts    []int64
	base      int64
	total     int64
	truncated bool
	done      bool
	waiters   map[chan struct{}]struct{}
}

func newChunkBuf() *chunkBuf {
	return &chunkBuf{waiters: make(map[chan struct{}]struct{})}
}

func (b *chunkBuf) appendBytes(p []byte) {
	if len(p) == 0 {
		return
	}
	cp := append([]byte(nil), p...)
	b.mu.Lock()
	if len(cp) > maxJobBufferBytes {
		drop := len(cp) - maxJobBufferBytes
		b.total += int64(drop)
		cp = cp[drop:]
		b.chunks = nil
		b.starts = nil
		b.base = b.total
		b.truncated = true
	}
	b.starts = append(b.starts, b.total)
	b.chunks = append(b.chunks, cp)
	b.total += int64(len(cp))
	for len(b.chunks) > 1 && b.total-b.base > maxJobBufferBytes {
		b.chunks = b.chunks[1:]
		b.starts = b.starts[1:]
		b.base = b.starts[0]
		b.truncated = true
	}
	for ch := range b.waiters {
		close(ch)
		delete(b.waiters, ch)
	}
	b.mu.Unlock()
}

func (b *chunkBuf) notifyDone() {
	b.mu.Lock()
	b.done = true
	for ch := range b.waiters {
		close(ch)
		delete(b.waiters, ch)
	}
	b.mu.Unlock()
}

func (b *chunkBuf) isTruncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

func (b *chunkBuf) sliceOrSubscribe(cursor int64, maxBytes int, wantWait bool) (data []byte, cur, next int64, more bool, done bool, ch <-chan struct{}, unreg func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if maxBytes <= 0 {
		maxBytes = 65536
	}
	effCur := cursor
	if effCur < 0 {
		effCur = max(b.base, b.total-int64(maxBytes))
	} else if effCur < b.base {
		effCur = b.base
	} else if effCur > b.total {
		effCur = b.total
	}
	end := min(b.total, effCur+int64(maxBytes))
	next = end
	more = b.total > end
	done = b.done
	if end > effCur {
		out := make([]byte, end-effCur)
		idx := sort.Search(len(b.starts), func(i int) bool {
			return b.starts[i]+int64(len(b.chunks[i])) > effCur
		})
		for i := idx; i < len(b.chunks); i++ {
			st := b.starts[i]
			if st >= end {
				break
			}
			chunk := b.chunks[i]
			from := max(effCur, st)
			to := min(end, st+int64(len(chunk)))
			copy(out[from-effCur:to-effCur], chunk[from-st:to-st])
		}
		data = out
	}
	cur = effCur
	if !wantWait || done || (cursor >= 0 && len(data) > 0) || (cursor < 0 && len(data) > 0) {
		return data, cur, next, more, done, nil, nil
	}
	waitCh := make(chan struct{})
	b.waiters[waitCh] = struct{}{}
	return nil, cur, next, more, false, waitCh, func() {
		b.mu.Lock()
		delete(b.waiters, waitCh)
		b.mu.Unlock()
	}
}

func (b *chunkBuf) subscribeDone() (done bool, ch <-chan struct{}, unreg func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return true, nil, nil
	}
	waitCh := make(chan struct{})
	b.waiters[waitCh] = struct{}{}
	return false, waitCh, func() {
		b.mu.Lock()
		delete(b.waiters, waitCh)
		b.mu.Unlock()
	}
}

type ManagedJob struct {
	ID         string
	RequestID  string
	Actor      string
	SpecView   JobViewSpec
	Mode       string
	Persistent bool
	Visible    bool
	PTYMode    bool
	Cwd        string
	Created    int64

	mu                 sync.Mutex
	interactionBuf     *chunkBuf
	interactionStarted bool
	interactionMu      sync.Mutex
	Updated            int64
	State              string
	ExitCode           *int
	Signal             string
	Effect             string
	CancelRequested    bool
	exited             bool
	PID                int
	Cols               uint16
	Rows               uint16
	pty                ptycore.LocalPTY
	stdinW             io.WriteCloser
	tree               *ptycore.ManagedCommand
	buf                *chunkBuf
}

func (j *ManagedJob) Active() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.State == "running" && !j.exited
}

func (j *ManagedJob) View() JobView {
	j.mu.Lock()
	st := j.State
	ec := j.ExitCode
	sig := j.Signal
	ef := j.Effect
	pid := j.PID
	cols := int(j.Cols)
	rows := int(j.Rows)
	upd := j.Updated
	creq := j.CancelRequested
	j.mu.Unlock()
	if st == "running" || st == "succeeded" {
		ef = ""
	}
	return JobView{
		ID:              j.ID,
		Node:            "local",
		RequestID:       j.RequestID,
		Actor:           j.Actor,
		Spec:            j.SpecView,
		Mode:            j.Mode,
		Persistent:      j.Persistent,
		PID:             pid,
		Cwd:             j.Cwd,
		State:           st,
		Effect:          ef,
		ExitCode:        ec,
		Signal:          sig,
		Cols:            cols,
		Rows:            rows,
		Created:         j.Created,
		Updated:         upd,
		CancelRequested: creq,
		Truncated:       j.buf.isTruncated(),
	}
}

func BuildStreamChunkView(j *ManagedJob, raw []byte, cur, next int64, more bool, encoding string) StreamChunkView {
	v := j.View()
	ch := StreamChunkView{
		Job:         v,
		StdoutBytes: len(raw),
		Cursor:      cur,
		NextCursor:  next,
		Offset:      next,
		More:        more,
	}
	if strings.EqualFold(encoding, "base64") {
		if len(raw) > 0 {
			ch.StdoutBase64 = base64.StdEncoding.EncodeToString(raw)
		}
		return ch
	}
	if len(raw) > 0 {
		s := string(raw)
		if !utf8.Valid(raw) {
			s = strings.ToValidUTF8(s, "\ufffd")
		}
		ch.Stdout = s
		ch.Text = s
	}
	return ch
}

type idemReservation struct {
	fp    string
	ready chan struct{}
	job   *ManagedJob
	err   error
}

type Runner struct {
	Dir  string
	Home string

	mu       sync.Mutex
	inflight int
	jobs     map[string]*ManagedJob
	idem     map[string]*idemReservation
}

func NewRunner(dir string) *Runner {
	home, _ := os.UserHomeDir()
	if home == "" || home == "/" {
		home = os.TempDir()
	}
	return &Runner{
		Dir:  dir,
		Home: home,
		jobs: make(map[string]*ManagedJob),
		idem: make(map[string]*idemReservation),
	}
}

type RuntimeSummary struct {
	NativeTools    *authinit.NativeTools `json:"native_tools,omitempty"`
	Authorization  *authinit.Status      `json:"authorization,omitempty"`
	Hostname       string                `json:"hostname"`
	OS             string                `json:"os"`
	Arch           string                `json:"arch"`
	CPUs           int                   `json:"cpus"`
	Shell          string                `json:"shell"`
	Version        string                `json:"version"`
	ActiveJobs     int                   `json:"active_jobs"`
	ActiveSessions int                   `json:"active_sessions"`
	MaxActive      int                   `json:"max_active"`
}

func (r *Runner) RuntimeInfo() RuntimeSummary {
	host, _ := os.Hostname()
	r.mu.Lock()
	activeJ, activeS := 0, 0
	for _, j := range r.jobs {
		if j.Active() {
			activeJ++
			if j.Persistent {
				activeS++
			}
		}
	}
	r.mu.Unlock()
	return RuntimeSummary{
		NativeTools:    authinit.ObserveNativeTools(false),
		Authorization:  authinit.Snapshot(r.Dir),
		Hostname:       host,
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		CPUs:           runtime.NumCPU(),
		Shell:          ptycore.UserShell(),
		Version:        version.AgentVersion,
		ActiveJobs:     activeJ,
		ActiveSessions: activeS,
		MaxActive:      MaxActiveJobs,
	}
}

func randJobID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (r *Runner) resolveCwd(raw string) string {
	c := strings.TrimSpace(raw)
	if c == "" || c == "~" {
		return r.Home
	}
	if strings.HasPrefix(c, "~/") || strings.HasPrefix(c, `~\`) {
		return filepath.Join(r.Home, c[2:])
	}
	return c
}

func (r *Runner) activeCountLocked() int {
	n := r.inflight
	for _, j := range r.jobs {
		if j.Active() {
			n++
		}
	}
	return n
}

func (r *Runner) evictOneFinishedLocked() {
	var oldestKey string
	var oldestJob *ManagedJob
	for k, existing := range r.jobs {
		if existing.Active() {
			continue
		}
		if oldestJob == nil || existing.Created < oldestJob.Created {
			oldestKey = k
			oldestJob = existing
		}
	}
	if oldestJob != nil {
		delete(r.jobs, oldestKey)
		if oldestJob.RequestID != "" {
			idemKey := oldestJob.Actor + "|" + oldestJob.RequestID
			if res, ok := r.idem[idemKey]; ok && res.job == oldestJob {
				delete(r.idem, idemKey)
			}
		}
	}
}

func (r *Runner) Start(sp JobSpec) (*ManagedJob, error) {
	job, _, err := r.StartWithIdempotency(sp)
	return job, err
}

func (r *Runner) StartWithIdempotency(sp JobSpec) (*ManagedJob, bool, error) {
	if sp.TimeoutS < 0 || int64(sp.TimeoutS) > 9223372036 {
		return nil, false, errors.New("超时秒数超出有效范围")
	}
	if sp.Persistent {
		sp.TimeoutS = 0
	}

	if sp.Command != "" && len(sp.Argv) > 0 {
		return nil, false, errors.New("command 与 argv 不能同时指定")
	}
	if !sp.Persistent && sp.Command == "" && len(sp.Argv) == 0 {
		return nil, false, errors.New("缺少要执行的 command 或 argv")
	}
	actor := sp.Actor
	if actor == "" {
		actor = "owner"
	}
	usePTY := sp.PTY || strings.EqualFold(sp.Mode, "pty")
	if sp.Visible && (!sp.Persistent || !usePTY || !ptycore.VisibleAvailable()) {
		return nil, false, errors.New("现场可见终端需要已登录桌面及持久 PTY")
	}
	mode := sp.Mode
	if mode == "" {
		if usePTY {
			mode = "pty"
		} else {
			mode = "exec"
		}
	}
	cwd := r.resolveCwd(sp.Cwd)
	reqID := strings.TrimSpace(sp.RequestID)
	stdinB64 := base64.StdEncoding.EncodeToString(sp.Stdin)
	fpBytes, _ := json.Marshal([]any{
		sp.Persistent, sp.Visible, usePTY, sp.KeepStdin, cwd, sp.Command, sp.InitialCommand,
		sp.Argv, sp.Env, stdinB64, sp.Cols, sp.Rows, sp.TimeoutS,
	})
	sum := sha256.Sum256(fpBytes)
	fp := hex.EncodeToString(sum[:])

	var idemKey string
	var reservation *idemReservation

	r.mu.Lock()
	if reqID != "" {
		idemKey = actor + "|" + reqID
		if existing, ok := r.idem[idemKey]; ok {
			fpMatch := existing.fp == fp
			ready := existing.ready
			r.mu.Unlock()
			if !fpMatch {
				return nil, false, errors.New("request_id 被重复用于不同的执行意图")
			}
			<-ready
			if existing.err != nil {
				return nil, false, existing.err
			}
			return existing.job, true, nil
		}
	}
	if r.activeCountLocked() >= MaxActiveJobs {
		r.mu.Unlock()
		return nil, false, ErrCapacity
	}
	if len(r.jobs) >= maxRetainedJobs {
		r.evictOneFinishedLocked()
	}
	r.inflight++
	if idemKey != "" {
		reservation = &idemReservation{fp: fp, ready: make(chan struct{})}
		r.idem[idemKey] = reservation
	}
	r.mu.Unlock()

	failSpawn := func(err error) (*ManagedJob, bool, error) {
		r.mu.Lock()
		r.inflight--
		if reservation != nil {
			delete(r.idem, idemKey)
			reservation.err = err
			close(reservation.ready)
		}
		r.mu.Unlock()
		return nil, false, err
	}

	id := randJobID()
	envList := ptycore.MergeEnv(os.Environ(), sp.Env)
	cols, rows := sp.Cols, sp.Rows
	if sp.Visible && cols < 120 {
		cols = 120
	}
	if cols == 0 {
		cols = 120
	}
	if rows == 0 {
		rows = 36
	}
	nowMs := time.Now().UnixMilli()
	job := &ManagedJob{
		ID:         id,
		RequestID:  reqID,
		Actor:      actor,
		Mode:       mode,
		Persistent: sp.Persistent,
		Visible:    sp.Visible,
		PTYMode:    usePTY,
		Cwd:        cwd,
		Created:    nowMs,
		Updated:    nowMs,
		State:      "running",
		Effect:     "unknown",
		Cols:       cols,
		Rows:       rows,
		buf:        newChunkBuf(),
		SpecView: JobViewSpec{
			Workspace:      sp.Workspace,
			RequestID:      reqID,
			Mode:           mode,
			Persistent:     sp.Persistent,
			Visible:        sp.Visible,
			Cwd:            cwd,
			Command:        sp.Command,
			InitialCommand: sp.InitialCommand,
			Argv:           append([]string(nil), sp.Argv...),
			Env:            sp.Env,
			TimeoutS:       sp.TimeoutS,
			Cols:           cols,
			Rows:           rows,
			Label:          sp.Label,
		},
	}

	if usePTY {
		lp, err := ptycore.StartLocalPTY(ptycore.LaunchSpec{
			ID:         id,
			Dir:        r.Dir,
			Cwd:        cwd,
			Command:    sp.Command,
			Argv:       sp.Argv,
			Env:        envList,
			Cols:       cols,
			Rows:       rows,
			Persistent: sp.Persistent,
		})
		if err != nil {
			return failSpawn(err)
		}
		if sp.Visible {
			job.interactionBuf = newChunkBuf()
			view, e := ptycore.AttachVisiblePTY(lp, job.publishInteraction)
			if e != nil {
				_ = lp.Signal("SIGKILL", false)
				go func() { _, _, _ = lp.Wait(); _ = lp.Close() }()
				return failSpawn(e)
			}
			lp = view
		}
		job.pty = lp
		job.PID = lp.PID()
		if len(sp.Stdin) > 0 {
			_, _ = lp.Write(sp.Stdin)
		}
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			var tmp [8192]byte
			for {
				n, rErr := lp.Read(tmp[:])
				if n > 0 {
					job.buf.appendBytes(tmp[:n])
				}
				if rErr != nil {
					break
				}
			}
		}()
		go func() {
			code, sigStr, _ := lp.Wait()
			job.mu.Lock()
			job.exited = true
			job.mu.Unlock()
			_ = lp.Close()
			select {
			case <-readDone:
			case <-time.After(250 * time.Millisecond):
			}
			job.mu.Lock()
			job.ExitCode = code
			job.Signal = sigStr
			job.Updated = time.Now().UnixMilli()
			if job.State == "running" {
				if code != nil && *code == 0 {
					job.State = "succeeded"
					job.Effect = ""
				} else {
					job.State = "failed"
				}
			}
			job.mu.Unlock()
			job.buf.notifyDone()
			if job.interactionBuf != nil {
				job.interactionBuf.notifyDone()
			}
		}()
	} else {
		var cmd *exec.Cmd
		if sp.Persistent || sp.Command != "" {
			cmd = ptycore.BuildShellCommand(ptycore.UserShell(), sp.Command, sp.Persistent)
		} else {
			cmd = exec.Command(sp.Argv[0], sp.Argv[1:]...)
		}
		cmd.Dir = cwd
		cmd.Env = envList
		stdinPipe, err := cmd.StdinPipe()
		if err != nil {
			return failSpawn(err)
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			_ = stdinPipe.Close()
			return failSpawn(err)
		}
		cmd.Stdout = outW
		cmd.Stderr = outW
		tree, err := ptycore.StartManagedCommand(cmd)
		if err != nil {
			_ = stdinPipe.Close()
			_ = outR.Close()
			_ = outW.Close()
			return failSpawn(err)
		}
		_ = outW.Close()
		job.tree = tree
		job.stdinW = stdinPipe
		if cmd.Process != nil {
			job.PID = cmd.Process.Pid
		}
		if len(sp.Stdin) > 0 {
			_, _ = stdinPipe.Write(sp.Stdin)
		}
		if !sp.Persistent && !sp.KeepStdin {
			_ = stdinPipe.Close()
			job.stdinW = nil
		}
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			var tmp [8192]byte
			for {
				n, rErr := outR.Read(tmp[:])
				if n > 0 {
					job.buf.appendBytes(tmp[:n])
				}
				if rErr != nil {
					break
				}
			}
			_ = outR.Close()
		}()
		go func() {
			wErr := cmd.Wait()
			if closeErr := tree.Close(); closeErr != nil {
				job.buf.appendBytes([]byte("\n[magterm] " + closeErr.Error() + "\n"))
				wErr = errors.Join(wErr, closeErr)
			}
			job.mu.Lock()
			job.exited = true
			if job.stdinW != nil {
				_ = job.stdinW.Close()
				job.stdinW = nil
			}
			job.mu.Unlock()
			select {
			case <-readDone:
			case <-time.After(250 * time.Millisecond):
				_ = outR.Close()
				<-readDone
			}
			code := 0
			if cmd.ProcessState != nil {
				code = cmd.ProcessState.ExitCode()
			}
			if code == 0 && wErr != nil {
				code = 1
			}
			job.mu.Lock()
			job.ExitCode = &code
			job.Updated = time.Now().UnixMilli()
			if job.State == "running" {
				if code == 0 && wErr == nil {
					job.State = "succeeded"
					job.Effect = ""
				} else {
					job.State = "failed"
				}
			}
			job.mu.Unlock()
			job.buf.notifyDone()
		}()
	}

	r.mu.Lock()
	r.inflight--
	r.jobs[id] = job
	if reservation != nil {
		reservation.job = job
		close(reservation.ready)
	}
	r.mu.Unlock()
	if sp.TimeoutS > 0 {
		timer := time.AfterFunc(time.Duration(sp.TimeoutS)*time.Second, func() {
			if err := r.cancelAs(job.Actor, job.ID, "timed_out"); err != nil {
				job.buf.appendBytes([]byte("\n[magterm] timeout cancellation failed: " + err.Error() + "\n"))
			}
		})
		go func() {
			for {
				done, ch, unreg := job.buf.subscribeDone()
				if done {
					timer.Stop()
					return
				}
				<-ch
				unreg()
			}
		}()
	}
	return job, false, nil
}

func (r *Runner) Get(actor, id string) (*ManagedJob, error) {
	return r.getAuthorized(actor, id)
}

func (r *Runner) getAuthorized(actor, id string) (*ManagedJob, error) {
	r.mu.Lock()
	j := r.jobs[strings.TrimSpace(id)]
	r.mu.Unlock()
	if j == nil || (actor != "owner" && j.Actor != actor) {
		return nil, ErrNotFound
	}
	return j, nil
}

func (r *Runner) WaitOutput(ctx context.Context, actor, id string, cursor int64, waitMs, maxBytes int) (*ManagedJob, []byte, int64, int64, bool, error) {
	j, err := r.getAuthorized(actor, id)
	if err != nil {
		return nil, nil, 0, 0, false, err
	}
	data, cur, next, more, _, err := waitChunkOutput(ctx, j.buf, cursor, waitMs, maxBytes)
	return j, data, cur, next, more, err
}

func waitChunkOutput(ctx context.Context, buf *chunkBuf, cursor int64, waitMs, maxBytes int) ([]byte, int64, int64, bool, bool, error) {
	return waitChunkOutputDuration(ctx, buf, cursor, time.Duration(min(max(waitMs, 0), MaxYieldMs))*time.Millisecond, maxBytes)
}
func waitChunkOutputDuration(ctx context.Context, buf *chunkBuf, cursor int64, wait time.Duration, maxBytes int) ([]byte, int64, int64, bool, bool, error) {
	deadline := time.Now().Add(wait)
	for {
		canWait := wait > 0 && time.Now().Before(deadline)
		data, cur, next, more, done, ch, unreg := buf.sliceOrSubscribe(cursor, maxBytes, canWait)
		if ch == nil {
			return data, cur, next, more, done, nil
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			unreg()
			data, cur, next, more, done, _, _ = buf.sliceOrSubscribe(cursor, maxBytes, false)
			return data, cur, next, more, done, nil
		}
		timer := time.NewTimer(rem)
		select {
		case <-ch:
			timer.Stop()
			unreg()
		case <-timer.C:
			unreg()
			data, cur, next, more, done, _, _ = buf.sliceOrSubscribe(cursor, maxBytes, false)
			return data, cur, next, more, done, nil
		case <-ctx.Done():
			timer.Stop()
			unreg()
			return nil, 0, 0, false, false, ctx.Err()
		}
	}
}

func (r *Runner) WaitCompletion(ctx context.Context, j *ManagedJob, waitMs int) {
	clampedMs := min(max(waitMs, 0), MaxYieldMs)
	if clampedMs <= 0 {
		return
	}
	deadline := time.Now().Add(time.Duration(clampedMs) * time.Millisecond)
	for {
		done, ch, unreg := j.buf.subscribeDone()
		// Process exit and a published terminal receipt are distinct: the
		// output reader may still be draining after exited becomes true.
		j.mu.Lock()
		terminal := j.State != "running"
		j.mu.Unlock()
		if done || terminal {
			if unreg != nil {
				unreg()
			}
			return
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			unreg()
			return
		}
		timer := time.NewTimer(rem)
		select {
		case <-ch:
			timer.Stop()
			unreg()
		case <-timer.C:
			unreg()
			return
		case <-ctx.Done():
			timer.Stop()
			unreg()
			return
		}
	}
}

func (r *Runner) WriteInput(actor, id string, data []byte, eof bool) error {
	j, err := r.getAuthorized(actor, id)
	if err != nil {
		return err
	}
	j.mu.Lock()
	if j.State != "running" || j.exited {
		j.mu.Unlock()
		return errors.New("进程已结束，无法继续写入输入")
	}
	lp := j.pty
	sw := j.stdinW
	if eof {
		j.stdinW = nil
	}
	j.Updated = time.Now().UnixMilli()
	j.mu.Unlock()
	if len(data) > 0 {
		if lp != nil {
			if _, err := lp.Write(data); err != nil {
				return err
			}
		} else if sw != nil {
			if _, err := sw.Write(data); err != nil {
				return err
			}
		}
	}
	if eof && sw != nil {
		_ = sw.Close()
	}
	return nil
}

func (r *Runner) Resize(actor, id string, cols, rows uint16) (*ManagedJob, error) {
	j, err := r.getAuthorized(actor, id)
	if err != nil {
		return nil, err
	}
	j.mu.Lock()
	lp := j.pty
	j.Cols = cols
	j.Rows = rows
	j.Updated = time.Now().UnixMilli()
	j.mu.Unlock()
	if lp != nil {
		if err := lp.Resize(cols, rows); err != nil {
			return nil, err
		}
	}
	return j, nil
}

func (r *Runner) Signal(actor, id, sig string) error {
	j, err := r.getAuthorized(actor, id)
	if err != nil {
		return err
	}
	j.mu.Lock()
	if j.State != "running" || j.exited {
		j.mu.Unlock()
		return nil
	}
	lp := j.pty
	tree := j.tree
	pers := j.Persistent
	j.Updated = time.Now().UnixMilli()
	j.mu.Unlock()
	if lp != nil {
		return lp.Signal(sig, pers)
	}
	if tree == nil {
		return nil
	}
	return tree.Signal(sig)
}

func (r *Runner) Cancel(actor, id string) error {
	return r.cancelAs(actor, id, "cancelled")
}

func (r *Runner) cancelAs(actor, id, state string) error {
	j, err := r.getAuthorized(actor, id)
	if err != nil {
		return err
	}
	j.mu.Lock()
	if j.State != "running" || j.exited {
		j.mu.Unlock()
		return nil
	}
	lp := j.pty
	if lp == nil && j.tree != nil {
		if err := j.tree.Terminate(); err != nil {
			j.mu.Unlock()
			return err
		}
	}
	j.State = state
	j.CancelRequested = true
	j.Updated = time.Now().UnixMilli()
	pers := j.Persistent
	j.mu.Unlock()
	if lp != nil {
		_ = lp.Signal("SIGTERM", pers)
		_ = lp.Close()
	}
	return nil
}

func (r *Runner) CancelAllWithReceipt() (cancelledJobs int, closedSessions int) {
	r.mu.Lock()
	type item struct {
		id         string
		persistent bool
	}
	items := make([]item, 0, len(r.jobs))
	for id, j := range r.jobs {
		if j.Active() {
			items = append(items, item{id: id, persistent: j.Persistent})
		}
	}
	r.mu.Unlock()
	for _, it := range items {
		if r.Cancel("owner", it.id) == nil {
			if it.persistent {
				closedSessions++
			} else {
				cancelledJobs++
			}
		}
	}
	return cancelledJobs, closedSessions
}

func (r *Runner) CloseAll() {
	_, _ = r.CancelAllWithReceipt()
}

func (r *Runner) List(actor string, sessionsOnly bool) []*ManagedJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*ManagedJob
	for _, j := range r.jobs {
		if actor != "owner" && j.Actor != actor {
			continue
		}
		if sessionsOnly && (!j.Persistent || !j.Active()) {
			continue
		}
		out = append(out, j)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Created > out[k].Created })
	return out
}

// Input is read continuously by the existing visible console. A reply does
// not advance the read cursor; the next submission may already be buffered.
func (j *ManagedJob) HasVisibleWait() bool {
	j.interactionMu.Lock()
	defer j.interactionMu.Unlock()
	return j.interactionStarted
}
func (j *ManagedJob) publishInteraction(event ptycore.InteractionEvent) {
	if j.interactionBuf == nil {
		return
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return
	}
	j.interactionBuf.appendBytes(append(raw, '\n'))
	if event.State == "canceled" {
		j.interactionBuf.notifyDone()
	}
}
func (r *Runner) BeginVisibleWait(actor, id, prompt string, policy ...ptycore.InteractionPolicy) (bool, error) {
	j, e := r.getAuthorized(actor, id)
	if e != nil {
		return false, e
	}
	j.interactionMu.Lock()
	defer j.interactionMu.Unlock()
	j.mu.Lock()
	lp, ok := j.pty.(ptycore.VisibleInteraction)
	active := j.Visible && j.State == "running" && !j.exited
	j.mu.Unlock()
	if !ok || !active {
		return false, errors.New("现场终端不可用")
	}
	started, e := lp.ReplyInteraction(prompt, policy...)
	if e != nil {
		return false, e
	}
	j.interactionStarted = true
	return started, nil
}
func (r *Runner) WaitInteraction(ctx context.Context, actor, id string, cursor int64, waitMs int, transport ...int) (events []ptycore.InteractionEvent, cur, next int64, more, active bool, err error) {
	j, e := r.getAuthorized(actor, id)
	if e != nil {
		err = e
		return
	}
	if cursor < 0 || !j.HasVisibleWait() || j.interactionBuf == nil {
		err = errors.New("需要有效的现场交互游标及已开启的输入等待")
		return
	}
	j.mu.Lock()
	lp, _ := j.pty.(ptycore.VisibleInteraction)
	j.mu.Unlock()
	cur = cursor
	next = cursor
	active = true
	// Preserve whole-record cursors and replay; an extension alone does not
	// wake the AI before the answer or actual round timeout.
	read := func(wait time.Duration) error {
		data, actual, end, m, done, e := waitChunkOutputDuration(ctx, j.interactionBuf, next, wait, 128<<10)
		if e != nil {
			return e
		}
		if actual != next {
			if len(events) == 0 {
				cur = actual
			}
			more = true
		}
		chunkActive := !done
		if len(data) > 0 {
			n := bytes.LastIndexByte(data, '\n') + 1
			if n == 0 {
				return errors.New("现场交互游标不是完整记录边界")
			}
			if n < len(data) {
				end = actual + int64(n)
				m = true
			}
			part, pErr := ptycore.ParseInteractionLines(data[:n], actual, end, m, chunkActive, actual != next)
			if pErr != nil {
				return errors.New("现场交互游标不是完整记录边界")
			}
			events = append(events, part.Events...)
			chunkActive = part.Active
		}
		next = end
		more = more || m
		active = chunkActive
		return nil
	}
	if err = read(0); err != nil {
		return
	}
	ready := func() bool { return ptycore.InteractionReady(events) || more || !active || cur != cursor }
	if waitMs <= 0 || ready() {
		return
	}
	budget := time.Duration(min(max(waitMs, 0), ptycore.MaxInteractionMs)) * time.Millisecond
	if lp != nil {
		var stop func(bool)
		stop, budget = lp.BeginInteractionRead(waitMs)
		defer func() { stop(ptycore.InteractionReady(events)) }()
	}
	if len(transport) > 0 {
		budget = ptycore.InteractionTransportBudget(budget, transport[0])
	}
	deadline := time.Now().Add(budget)
	for !ready() && time.Now().Before(deadline) {
		if err = read(time.Until(deadline)); err != nil {
			return
		}
	}
	return
}

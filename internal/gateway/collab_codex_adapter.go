package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
)

const defaultCodexWakeTurnTimeout = 10 * time.Minute

var codexLocatorUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// CodexCLIAdapter implements engine.CollabResumeAdapter for local authorized
// Codex CLI sessions via the existing local app-server control socket.
// Standalone stdio is retained for protocol fixtures, never used to infer
// that a thread in a different process is idle.
//
// Safety invariants:
//   - Never creates a new thread (never calls thread/start).
//   - Never widens sandbox or approval permissions (thread/resume passes threadId only).
//   - Rejects unknown UUIDs, non-idle threads, and mismatched working directories.
//   - Single-flight per threadId prevents concurrent double-resume.
//   - Links live background turns to HumanGate (RegisterInFlightDispatch) so owner
//     emergency stop interrupts the exact accepted turn on a shared host;
//     a standalone fixture subprocess is terminated.
type CodexCLIAdapter struct {
	Store       *engine.Store
	Binary      string
	Args        []string // optional override for tests; defaults to ["app-server", "--listen", "stdio://"]
	Env         []string // optional override for tests; defaults to os.Environ()
	TurnTimeout time.Duration
	SharedHost  bool   // connects to existing host, which must not be killed
	SocketPath  string // optional isolated local socket; default is Codex control socket

	mu     sync.Mutex
	closed bool
	active map[string]context.CancelFunc
	wg     sync.WaitGroup
}

func NewCodexCLIAdapter(store *engine.Store, binary string) *CodexCLIAdapter {
	return &CodexCLIAdapter{
		Store:       store,
		Binary:      strings.TrimSpace(binary),
		TurnTimeout: defaultCodexWakeTurnTimeout,
		active:      map[string]context.CancelFunc{},
	}
}

// RegisterDefaultCollabWakeAdapters probes for supported local CLI hosts and
// registers production resume adapters without failing if a CLI is absent.
func RegisterDefaultCollabWakeAdapters(store *engine.Store) func() {
	if store == nil {
		return func() {}
	}
	bin, err := exec.LookPath("codex")
	if err != nil || strings.TrimSpace(bin) == "" {
		return func() {}
	}
	adapter := NewCodexCLIAdapter(store, bin)
	adapter.SharedHost = true
	store.RegisterCollabResumeAdapter("codex-cli", adapter)
	return func() {
		store.RegisterCollabResumeAdapter("codex-cli", nil)
		adapter.Close()
	}
}

// Close cancels all active woken turns and waits for their subprocesses to exit.
func (a *CodexCLIAdapter) Close() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.closed = true
	cancels := make([]context.CancelFunc, 0, len(a.active))
	for _, fn := range a.active {
		cancels = append(cancels, fn)
	}
	a.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	a.wg.Wait()
}

func (a *CodexCLIAdapter) hasActiveTurn(threadID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.active[threadID]
	return ok
}

func (a *CodexCLIAdapter) Available() bool {
	if !a.SharedHost {
		return strings.TrimSpace(a.Binary) != ""
	}
	path := a.SocketPath
	if path == "" {
		var err error
		path, err = defaultCodexSocket()
		if err != nil {
			return false
		}
	}
	st, err := os.Stat(path)
	return err == nil && st.Mode()&os.ModeSocket != 0
}

func (a *CodexCLIAdapter) binaryArgs() []string {
	if len(a.Args) > 0 {
		return a.Args
	}
	return []string{"app-server", "--listen", "stdio://"}
}

func (a *CodexCLIAdapter) turnTimeout() time.Duration {
	if a.TurnTimeout > 0 {
		return a.TurnTimeout
	}
	return defaultCodexWakeTurnTimeout
}

func canonicalCodexCwd(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	return cleaned
}

func validateCodexTarget(target engine.CollabResumeTarget) error {
	if strings.TrimSpace(target.Kind) != "" && target.Kind != "codex-cli" {
		return fmt.Errorf("unsupported host kind %q for codex-cli adapter", target.Kind)
	}
	if !codexLocatorUUID.MatchString(strings.TrimSpace(target.Locator)) {
		return errors.New("invalid codex-cli thread locator")
	}
	return nil
}

type codexRPCMsg struct {
	ID     *int64          `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *codexRPCError  `json:"error,omitempty"`
}

type codexRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type codexRPCSession struct {
	cmd       *exec.Cmd
	socket    *codexSocket
	stdin     io.WriteCloser
	msgs      chan codexRPCMsg
	done      chan struct{}
	stop      chan struct{}
	seq       int64
	completed []codexCompletedTurn // only small IDs, at most 16
	stopMu    sync.Mutex
	closed    bool
}

func (a *CodexCLIAdapter) startSession(procCtx context.Context, cwd string) (*codexRPCSession, error) {
	if a.SharedHost {
		path := a.SocketPath
		var err error
		if path == "" {
			path, err = defaultCodexSocket()
			if err != nil {
				return nil, err
			}
		}
		sock, err := dialCodexSocket(procCtx, path)
		if err != nil {
			return nil, err
		}
		sess := &codexRPCSession{socket: sock, msgs: make(chan codexRPCMsg, 32), done: make(chan struct{}), stop: make(chan struct{})}
		go func() {
			defer close(sess.done)
			defer close(sess.msgs)
			for {
				raw, e := sock.readMessage()
				if e != nil {
					return
				}
				var msg codexRPCMsg
				if json.Unmarshal(raw, &msg) != nil {
					continue
				}
				select {
				case sess.msgs <- msg:
				case <-procCtx.Done():
					return
				case <-sess.stop:
					return
				}
			}
		}()
		return sess, nil
	}

	if strings.TrimSpace(a.Binary) == "" {
		return nil, errors.New("codex CLI binary not configured")
	}
	cmd := exec.CommandContext(procCtx, a.Binary, a.binaryArgs()...)
	if strings.TrimSpace(cwd) != "" {
		if st, err := os.Stat(cwd); err == nil && st.IsDir() {
			cmd.Dir = cwd
		}
	}
	if len(a.Env) > 0 {
		cmd.Env = a.Env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}
	sess := &codexRPCSession{
		cmd:   cmd,
		stdin: stdin,
		msgs:  make(chan codexRPCMsg, 32),
		done:  make(chan struct{}),
		stop:  make(chan struct{}),
	}
	go func() {
		defer close(sess.done)
		defer close(sess.msgs)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var msg codexRPCMsg
			if json.Unmarshal([]byte(line), &msg) != nil {
				continue
			}
			select {
			case sess.msgs <- msg:
			case <-procCtx.Done():
				return
			case <-sess.stop:
				return
			}
		}
	}()
	return sess, nil
}

func (s *codexRPCSession) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if s.socket != nil {
		return s.socket.writeFrame(1, b)
	}
	b = append(b, '\n')
	_, err = s.stdin.Write(b)
	return err
}

func (s *codexRPCSession) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	s.seq++
	rid := s.seq
	req := map[string]any{
		"id":     rid,
		"method": method,
		"params": params,
	}
	if err := s.send(req); err != nil {
		return nil, fmt.Errorf("codex %s write: %w", method, err)
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case msg, ok := <-s.msgs:
			if !ok {
				return nil, fmt.Errorf("codex %s: app-server closed stream", method)
			}
			if msg.ID == nil || *msg.ID != rid {
				if msg.Method == "turn/completed" {
					s.rememberCompletion(msg.Params)
				}
				continue
			}
			if msg.Error != nil {
				return nil, fmt.Errorf("codex %s error %d: %s", method, msg.Error.Code, msg.Error.Message)
			}
			return msg.Result, nil
		}
	}
}

// Completion can arrive before the RPC reply (especially during interrupt).
// Retain only the last bounded set of identities, not model history.
type codexCompletedTurn struct{ ThreadID, TurnID string }

func (s *codexRPCSession) rememberCompletion(raw json.RawMessage) {
	c := decodeCodexCompletedTurn(raw)
	if c.ThreadID == "" || c.TurnID == "" {
		return
	}
	if len(s.completed) == 16 {
		s.completed = append(s.completed[:0], s.completed[1:]...)
	}
	s.completed = append(s.completed, c)
}
func (s *codexRPCSession) completedTurn(threadID, turnID string) bool {
	for _, c := range s.completed {
		if c.ThreadID == threadID && c.TurnID == turnID {
			return true
		}
	}
	return false
}
func (s *codexRPCSession) interruptAndConfirm(threadID, turnID string) bool {
	if s.completedTurn(threadID, turnID) {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = s.call(ctx, "turn/interrupt", map[string]any{"threadId": threadID, "turnId": turnID})
	if s.completedTurn(threadID, turnID) {
		return true
	}
	for {
		select {
		case <-ctx.Done():
			return false
		case msg, ok := <-s.msgs:
			if !ok {
				return false
			}
			if msg.Method == "turn/completed" && matchesCodexTurnCompleted(msg.Params, threadID, turnID) {
				return true
			}
		}
	}
}

func (s *codexRPCSession) terminate() {
	s.stopMu.Lock()
	if s.closed {
		s.stopMu.Unlock()
		return
	}
	s.closed = true
	close(s.stop)
	s.stopMu.Unlock()
	if s.socket != nil {
		s.socket.close()
		<-s.done
		return
	}
	_ = s.stdin.Close()
	waitDone := make(chan struct{})
	go func() {
		_ = s.cmd.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(1500 * time.Millisecond):
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		<-waitDone
	}
	<-s.done
}

func (s *codexRPCSession) initializeAndReadThread(ctx context.Context, target engine.CollabResumeTarget) error {
	if _, err := s.call(ctx, "initialize", map[string]any{
		"clientInfo": map[string]any{
			"name":    "magterm",
			"version": engine.Version,
			"title":   "Magterm Collab Wake Adapter",
		},
	}); err != nil {
		return err
	}
	if err := s.send(map[string]any{"method": "initialized"}); err != nil {
		return err
	}
	return s.readThread(ctx, target)
}

func (s *codexRPCSession) readThread(ctx context.Context, target engine.CollabResumeTarget) error {
	raw, err := s.call(ctx, "thread/read", map[string]any{
		"threadId":     target.Locator,
		"includeTurns": false,
	})
	if err != nil {
		return err
	}
	var resp struct {
		Thread struct {
			ID     string `json:"id"`
			Cwd    string `json:"cwd"`
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("codex thread/read decode: %w", err)
	}
	if resp.Thread.ID != target.Locator {
		return fmt.Errorf("codex thread/read identity mismatch: got %q want %q", resp.Thread.ID, target.Locator)
	}
	if resp.Thread.Status.Type != "idle" {
		return fmt.Errorf("codex thread %s is not idle (status=%q)", target.Locator, resp.Thread.Status.Type)
	}
	wantCwd := canonicalCodexCwd(target.Cwd)
	gotCwd := canonicalCodexCwd(resp.Thread.Cwd)
	if wantCwd != "" && wantCwd != gotCwd {
		return fmt.Errorf("codex thread cwd mismatch: got %q want %q", gotCwd, wantCwd)
	}
	return nil
}

func (a *CodexCLIAdapter) Verify(ctx context.Context, target engine.CollabResumeTarget) error {
	if err := validateCodexTarget(target); err != nil {
		return err
	}
	if a.hasActiveTurn(target.Locator) {
		return errors.New("codex thread already has an active wake turn")
	}
	sess, err := a.startSession(ctx, target.Cwd)
	if err != nil {
		return err
	}
	defer sess.terminate()
	return sess.initializeAndReadThread(ctx, target)
}

func (a *CodexCLIAdapter) Resume(ctx context.Context, target engine.CollabResumeTarget, prompt string) error {
	if err := validateCodexTarget(target); err != nil {
		return err
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return errors.New("wake prompt cannot be empty")
	}
	if IsHumanGateStopped(a.Store) {
		return errors.New("智能体已被主人紧急熔断停止")
	}

	turnBase, turnCancel := context.WithTimeout(context.Background(), a.turnTimeout())
	turnCtx, unregisterGate := RegisterInFlightDispatch(turnBase, a.Store)
	stopTurn := func() {
		turnCancel()
		unregisterGate()
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		stopTurn()
		return errors.New("codex wake adapter is closed")
	}
	if _, exists := a.active[target.Locator]; exists {
		a.mu.Unlock()
		stopTurn()
		return errors.New("codex thread already has an active wake turn")
	}
	a.active[target.Locator] = stopTurn
	// Register before Close can start Wait; covers the entire handshake.
	a.wg.Add(1)
	a.mu.Unlock()

	release := func() {
		a.mu.Lock()
		delete(a.active, target.Locator)
		a.mu.Unlock()
		stopTurn()
		a.wg.Done()
	}

	// For a shared host, keep the socket alive until the exact turn can be
	// interrupted. Closing a socket is not evidence that a server turn stopped.
	procCtx := turnCtx
	var stopSocket context.CancelFunc = func() {}
	if a.SharedHost {
		procCtx, stopSocket = context.WithCancel(context.Background())
	}
	cleanup := func() { stopSocket(); release() }
	if IsHumanGateStopped(a.Store) {
		cleanup()
		return errors.New("智能体已被主人紧急熔断停止")
	}
	sess, err := a.startSession(procCtx, target.Cwd)
	if err != nil {
		cleanup()
		return err
	}

	handshakeCtx, handshakeCancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-turnCtx.Done():
			handshakeCancel()
		case <-handshakeCtx.Done():
		}
	}()
	defer handshakeCancel()

	if err := sess.initializeAndReadThread(handshakeCtx, target); err != nil {
		sess.terminate()
		cleanup()
		return err
	}
	// Strictly pass threadId only; never widen sandbox or approval policy.
	resumeRaw, err := sess.call(handshakeCtx, "thread/resume", map[string]any{
		"threadId": target.Locator,
	})
	if err != nil {
		sess.terminate()
		cleanup()
		return err
	}
	var resumed struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err = json.Unmarshal(resumeRaw, &resumed); err != nil || resumed.Thread.ID != target.Locator {
		sess.terminate()
		cleanup()
		return errors.New("codex thread/resume identity mismatch")
	}
	if a.SharedHost {
		if err = sess.readThread(handshakeCtx, target); err != nil {
			sess.terminate()
			cleanup()
			return err
		}
	}
	if handshakeCtx.Err() != nil {
		sess.terminate()
		cleanup()
		return handshakeCtx.Err()
	}
	startCtx := handshakeCtx
	var startCancel context.CancelFunc = func() {}
	if a.SharedHost {
		startCtx, startCancel = context.WithTimeout(context.Background(), 12*time.Second)
	}
	startRaw, err := sess.call(startCtx, "turn/start", map[string]any{
		"threadId": target.Locator,
		"input": []map[string]any{
			{"type": "text", "text": prompt},
		},
	})
	startCancel()
	if err != nil {
		sess.terminate()
		cleanup()
		return err
	}
	var startResp struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err := json.Unmarshal(startRaw, &startResp); err != nil || strings.TrimSpace(startResp.Turn.ID) == "" {
		sess.terminate()
		cleanup()
		return errors.New("codex turn/start returned empty turn id")
	}
	turnID := startResp.Turn.ID

	// Keep the accepted turn connection alive until turn/completed,
	// process exit, timeout, adapter Close(), or HumanGate emergency stop.
	go func() {
		defer cleanup()
		defer sess.terminate()
		if sess.completedTurn(target.Locator, turnID) {
			return
		}
		for {
			select {
			case <-turnCtx.Done():
				if a.SharedHost && !sess.interruptAndConfirm(target.Locator, turnID) && a.Store != nil {
					_ = a.Store.Audit("owner", "collab.wake.interrupt_uncertain", target.Worker)
				}
				return
			case msg, ok := <-sess.msgs:
				if !ok {
					if a.SharedHost && a.Store != nil {
						_ = a.Store.Audit("owner", "collab.wake.transport_uncertain", target.Worker)
					}
					return
				}
				if msg.Method == "turn/completed" {
					if matchesCodexTurnCompleted(msg.Params, target.Locator, turnID) {
						return
					}
				}
			}
		}
	}()
	return nil
}

func decodeCodexCompletedTurn(raw json.RawMessage) codexCompletedTurn {
	var p struct {
		ThreadID string `json:"threadId"`
		Turn     struct {
			ID string `json:"id"`
		} `json:"turn"`
		TurnID string `json:"turnId"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return codexCompletedTurn{}
	}
	id := p.Turn.ID
	if id == "" {
		id = p.TurnID
	}
	return codexCompletedTurn{p.ThreadID, id}
}
func matchesCodexTurnCompleted(raw json.RawMessage, threadID, turnID string) bool {
	c := decodeCodexCompletedTurn(raw)
	return c.ThreadID != "" && c.TurnID != "" && c.ThreadID == threadID && c.TurnID == turnID
}

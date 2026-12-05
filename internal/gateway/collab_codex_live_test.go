package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"magterm/internal/engine"
)

// Opt-in only. Uses the operator's existing authenticated Codex CLI, creates
// one disposable fixture conversation, and grants access only to a temporary
// local Magterm store. Never reads credentials or resumes existing user chats.
func TestCodexLiveWakeACK(t *testing.T) {
	if os.Getenv("MAGTERM_REAL_CODEX_WAKE") != "1" {
		t.Skip("requires explicit live Codex model opt-in")
	}
	bin, err := exec.LookPath("codex")
	if err != nil {
		t.Fatal(err)
	}
	st, work := openCollabTestEnv(t)
	grants := engine.DefaultClientGrants()
	grants.AllowRemoteIngress = true
	token, err := st.NewClientWithGrants(engine.Admin, "codex-wake-fixture", "main", grants)
	if err != nil {
		t.Fatal(err)
	}
	var server *httptest.Server
	var ackMu sync.Mutex
	ackIDs := map[string]bool{}
	scoped := NewScopedMCPHandler(st, "http://127.0.0.1")
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			b, e := io.ReadAll(r.Body)
			if e != nil {
				http.Error(w, "read", 400)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(b))
			var rpc struct {
				Method string `json:"method"`
				Params struct {
					Name      string `json:"name"`
					Arguments struct {
						Capability string `json:"capability"`
						Operation  string `json:"operation"`
						Arguments  struct {
							MessageIDs []string `json:"message_ids"`
						} `json:"arguments"`
					} `json:"arguments"`
				} `json:"params"`
			}
			if json.Unmarshal(b, &rpc) == nil && rpc.Method == "tools/call" && rpc.Params.Name == "exec" && rpc.Params.Arguments.Capability == "collab" && rpc.Params.Arguments.Operation == "ack" {
				ackMu.Lock()
				for _, id := range rpc.Params.Arguments.Arguments.MessageIDs {
					ackIDs[id] = true
				}
				ackMu.Unlock()
			}
		}
		scoped.ServeHTTP(w, r)
	}))
	defer server.Close()
	a := NewCodexCLIAdapter(st, bin)
	a.Env = append(os.Environ(), "MAGTERM_FIXTURE_MCP_TOKEN="+token)
	// One dedicated host, kept loaded across both client connections. No
	// real daemon or existing conversation is touched.
	socketDir, err := os.MkdirTemp("/tmp", "mt-codex-wake-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(socketDir)
	sock := filepath.Join(socketDir, "host.sock")
	hostArgs := []string{"-c", fmt.Sprintf("mcp_servers={magterm_fixture={url=%q,bearer_token_env_var=\"MAGTERM_FIXTURE_MCP_TOKEN\"}}", server.URL+"/mcp"), "-c", "model_reasoning_effort=\"low\"", "app-server", "--listen", "unix://" + sock}
	host := exec.Command(bin, hostArgs...)
	host.Env = a.Env
	host.Dir = work
	host.Stderr = io.Discard
	host.Stdout = io.Discard
	if err = host.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Process.Kill(); _ = host.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if st, e := os.Stat(sock); e == nil && st.Mode()&os.ModeSocket != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture app-server unix socket unavailable")
		}
		time.Sleep(100 * time.Millisecond)
	}
	a.SocketPath = sock
	a.SharedHost = true

	defer a.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	// Fixture creation is separate from the adapter. Only the subsequent wake
	// may exercise production Resume, which must never call thread/start.
	sess, err := a.startSession(ctx, work)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.terminate()
	if _, err = sess.call(ctx, "initialize", map[string]any{"clientInfo": map[string]any{"name": "magterm-live-fixture", "version": engine.Version}}); err != nil {
		t.Fatal(err)
	}
	if err = sess.send(map[string]any{"method": "initialized"}); err != nil {
		t.Fatal(err)
	}
	raw, err := sess.call(ctx, "thread/start", map[string]any{"cwd": work, "sandbox": "read-only", "approvalPolicy": "never", "ephemeral": false})
	if err != nil {
		t.Fatal(err)
	}
	var started struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err = json.Unmarshal(raw, &started); err != nil || !codexLocatorUUID.MatchString(started.Thread.ID) {
		t.Fatal("missing fixture thread id")
	}
	tid := started.Thread.ID
	t.Log("fixture thread created; no existing user conversation selected")
	prompt := "This is a disposable Magterm integration test. Use ONLY the magterm_fixture MCP exec tool, never shell, files or other tools. Call exec with capability=collab, operation=checkin, arguments={role:\"live wake fixture\"}, cwd=" + work + ". If a handle ch_... is returned, save it and use it on all subsequent calls; if identity is native and no handle is returned, omit handle. Then call exec with capability=collab, operation=done, arguments={summary:\"fixture ready\"}. When later prompted to check a message, use the same identity and handle if returned with collab/inbox and exact message_id, then explicitly call collab/ack with arguments={message_ids:[that message id]} and the SAME handle if returned, and stop. Do not fabricate either action. For now stop after done."
	raw, err = sess.call(ctx, "turn/start", map[string]any{"threadId": tid, "input": []map[string]any{{"type": "text", "text": prompt}}})
	if err != nil {
		t.Fatal(err)
	}
	var startedTurn struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err = json.Unmarshal(raw, &startedTurn); err != nil || startedTurn.Turn.ID == "" {
		t.Fatal("missing initial turn")
	}
	wait := func() error {
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case msg, ok := <-sess.msgs:
				if !ok {
					return fmt.Errorf("initial model stream ended")
				}
				if msg.Method == "turn/completed" && matchesCodexTurnCompleted(msg.Params, tid, startedTurn.Turn.ID) {
					return nil
				}
			}
		}
	}
	if err = wait(); err != nil {
		t.Fatal(err)
	}
	// Keep the original host client attached but idle. The wake must use a distinct proxy.
	board, err := st.CollabBoard(engine.Admin, true, 20)
	if err != nil {
		t.Fatal(err)
	}
	var worker engine.CollabWorker
	for _, w := range board.Workers {
		if w.Actor == "codex-wake-fixture" {
			if worker.ID != "" {
				t.Fatal("more than one logical fixture worker")
			}
			worker = w
		}
	}
	t.Logf("fixture identity: kind=%s confirmed=%t lifecycle=%s", worker.IdentityKind, worker.HandleConfirmed, worker.Lifecycle)
	if worker.ID == "" || (worker.IdentityKind == "connection" && !worker.HandleConfirmed) {
		t.Fatalf("initial model did not confirm its own identity; workers=%d", len(board.Workers))
	}
	t.Logf("initial model registered and confirmed %s", worker.ID)
	if _, err = st.SetCollabLocator(engine.Admin, worker.ID, "codex-cli", tid, true); err != nil {
		t.Fatal(err)
	}
	st.RegisterCollabResumeAdapter("codex-cli", a)
	verifyCtx, verifyCancel := context.WithTimeout(ctx, 12*time.Second)
	err = a.Verify(verifyCtx, engine.CollabResumeTarget{Kind: "codex-cli", Locator: tid, Cwd: work})
	verifyCancel()
	if err != nil {
		t.Fatalf("shared real thread preflight: %v", err)
	}
	msg, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: worker.ID, Kind: "steer", Body: "Live test: explicitly acknowledge this exact message with collab/ack using your saved handle; no other action."})
	if err != nil {
		t.Fatal(err)
	}
	if msg.State != "queued" {
		t.Fatalf("fixture must begin queued: %s", msg.State)
	}
	wake, err := wakeCollabWithHumanGate(ctx, st, engine.Admin, "", worker.ID, msg.ID)
	if err != nil || wake.State != "wake_dispatched" {
		t.Fatalf("wake=%+v err=%v", wake, err)
	}
	t.Logf("production wake dispatched %s to original worker %s", msg.ID, worker.ID)
	for ctx.Err() == nil {
		got, found, err := st.GetCollabMessageByIDAdmin(engine.Admin, msg.ID)
		if err != nil || !found {
			t.Fatal("message disappeared", err)
		}
		if got.AcknowledgedAt > 0 && got.DeliveredWorker == worker.ID && func() bool { ackMu.Lock(); defer ackMu.Unlock(); return ackIDs[msg.ID] }() {
			var lifecycle string
			if err = st.DB.QueryRow("SELECT lifecycle FROM collab_wake_requests WHERE message_id=?", msg.ID).Scan(&lifecycle); err != nil {
				t.Fatal(err)
			}
			if lifecycle != "confirmed" {
				t.Fatalf("ACK not linked to wake lifecycle: %s", lifecycle)
			}
			board, err = st.CollabBoard(engine.Admin, true, 20)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, w := range board.Workers {
				if w.Actor == "codex-wake-fixture" {
					count++
				}
			}
			if count != 1 {
				t.Fatal("resume created another worker")
			}
			t.Logf("LIVE PASS: model ACK %s worker=%s state=%s lifecycle=%s", msg.ID, worker.ID, got.State, lifecycle)
			return
		}
		if !a.hasActiveTurn(tid) {
			t.Fatalf("real model turn finished without explicit ACK: state=%s transport_seen=%t", got.State, got.TransportSeen)
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("timed out awaiting real model explicit ACK")
}

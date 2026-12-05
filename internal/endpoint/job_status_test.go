package endpoint

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestNativeEndpointJobStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	r := NewRunner(t.TempDir())
	defer r.CloseAll()
	j, e := r.Start(JobSpec{Actor: "alice", Command: "printf FIRST; sleep 0.3; printf LAST; exit 7"})
	if e != nil {
		t.Fatal(e)
	}
	call := func(actor string, args map[string]any) (int, ToolReply) {
		t.Helper()
		args["id"] = j.ID
		b, _ := json.Marshal(args)
		req := httptest.NewRequest("POST", "/api/v1/dispatch/io", strings.NewReader(string(b)))
		out := httptest.NewRecorder()
		dispatchExecTool(out, req, r, actor, true, "io")
		var rep ToolReply
		_ = json.Unmarshal(out.Body.Bytes(), &rep)
		return out.Code, rep
	}
	if code, _ := call("bob", map[string]any{"stream": "status"}); code != 404 {
		t.Fatal(code)
	}
	if code, _ := call("alice", map[string]any{"stream": "status", "signal": "SIGTERM"}); code != 400 {
		t.Fatal(code)
	}
	code, rep := call("alice", map[string]any{"stream": "status", "yield_ms": 1500})
	if code != 200 || !strings.Contains(rep.Text, "state=failed exit=7") || strings.Contains(rep.Text, "LAST") {
		t.Fatal(code, rep)
	}
	code, rep = call("alice", map[string]any{"cursor": 0, "yield_ms": 0})
	if code != 200 || !strings.Contains(rep.Text, "exit=7") || !strings.Contains(rep.Text, "FIRSTLAST") {
		t.Fatal(code, rep)
	}
}

// The process has exited but the reader still owns output and the terminal receipt.
func TestWaitCompletionDoesNotReturnDuringOutputDrain(t *testing.T) {
	j := &ManagedJob{State: "running", exited: true, buf: newChunkBuf()}
	r := NewRunner(t.TempDir())
	defer r.CloseAll()
	finished := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() { r.WaitCompletion(ctx, j, 2500); close(finished) }()
	for {
		j.buf.mu.Lock()
		subscribed := len(j.buf.waiters) > 0
		j.buf.mu.Unlock()
		if subscribed {
			break
		}
		select {
		case <-finished:
			t.Fatal("returned before terminal receipt")
		case <-ctx.Done():
			t.Fatal("waiter never subscribed")
		case <-time.After(time.Millisecond):
		}
	}
	j.mu.Lock()
	j.State = "failed"
	code := 7
	j.ExitCode = &code
	j.mu.Unlock()
	j.buf.notifyDone()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("terminal receipt did not wake waiter")
	}
	if v := j.View(); v.State != "failed" || v.ExitCode == nil || *v.ExitCode != 7 {
		t.Fatal(v)
	}
}

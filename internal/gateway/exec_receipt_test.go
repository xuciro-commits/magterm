package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"magterm/internal/engine"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestExecCancelledWaitKeepsJobHandle(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	r, e := Local(s, engine.Admin)(ctx, "exec", json.RawMessage(`{"workspace":"ws","command":"sleep 3","yield_ms":3000}`))
	if e != nil || !r.IsError || r.Effect != engine.EffectUnknown {
		t.Fatalf("missing interrupted receipt: %+v %v", r, e)
	}
	id, _ := r.Structured["job"].(string)
	if id == "" || !strings.Contains(r.Text, id) {
		t.Fatal("missing durable job id")
	}
	defer s.Cancel(engine.Admin, id)
	j, e := s.Job(engine.Admin, id)
	if e != nil || !j.Active() {
		t.Fatalf("lost created job: %+v %v", j, e)
	}
}

func TestSessionOpenInitialCommandFingerprint(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	d := Local(s, engine.Admin)
	raw := json.RawMessage(`{"workspace":"ws","action":"open","request_id":"session-key","command":"printf first","yield_ms":200}`)
	rep, e := d(context.Background(), "session", raw)
	if e != nil || rep.IsError {
		t.Fatalf("open %v %+v", e, rep)
	}
	jobs, e := s.Sessions(engine.Admin)
	if e != nil || len(jobs) != 1 {
		t.Fatalf("sessions %v %v", jobs, e)
	}
	defer s.Cancel(engine.Admin, jobs[0].ID)
	if _, e = d(context.Background(), "session", json.RawMessage(`{"workspace":"ws","action":"open","request_id":"session-key","command":"printf second"}`)); e == nil || engine.ErrorEffect(e) != engine.EffectNone {
		t.Fatalf("session collision: %v", e)
	}
	rep, e = d(context.Background(), "session", raw)
	if e != nil || rep.IsError || !strings.Contains(rep.Text, "reused=true") {
		t.Fatalf("session replay %v %+v", e, rep)
	}
}

func TestLocalCompletedExecLargeOutputReceipt(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "work", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	d := Local(s, engine.Admin)
	ctx := context.Background()
	const size = 400000
	call := func(name string, args map[string]any) ToolReply {
		t.Helper()
		raw, _ := json.Marshal(args)
		r, err := d(ctx, name, raw)
		if err != nil || r.IsError {
			t.Fatalf("%s failed: %v %.200s", name, err, r.Text)
		}
		return r
	}
	r := call("exec", map[string]any{
		"workspace": "work",
		"command":   "head -c " + strconv.Itoa(size) + " /dev/zero | tr '\\000' X",
		"yield_ms":  10000,
	})
	hdr, _, _ := strings.Cut(r.Text, "\n")
	id := extractHeaderToken(hdr, "job=")
	if id == "" || !strings.Contains(hdr, "exit=0") {
		t.Fatalf("expected completed job, got %q", hdr)
	}
	if !strings.Contains(hdr, "more=true") || extractHeaderToken(hdr, "cursor=") != "0" || extractHeaderToken(hdr, "next_cursor=") == "" {
		t.Fatalf("completed exec must disclose retained output continuation: %q", hdr)
	}
	if !strings.Contains(r.Text, "cursor=0,encoding=\"base64\"") {
		t.Fatal("preview omission must offer exact byte-recovery cursor")
	}
	var cursor int64
	var actual strings.Builder
	for i := 0; i < 8; i++ {
		r := call("io", map[string]any{"id": id, "cursor": cursor, "encoding": "base64", "yield_ms": 0})
		hdr, _, _ := strings.Cut(r.Text, "\n")
		n, err := strconv.ParseInt(extractHeaderToken(hdr, "next_cursor="), 10, 64)
		if err != nil || n <= cursor {
			t.Fatalf("bad continuation %d: %q (%v)", cursor, hdr, err)
		}
		b, err := base64.StdEncoding.DecodeString(extractHeaderToken(r.Text, "stdout_base64="))
		if err != nil {
			t.Fatal(err)
		}
		actual.Write(b)
		cursor = n
		if strings.Contains(hdr, "more=false") {
			break
		}
	}
	if actual.String() != strings.Repeat("X", size) {
		t.Fatalf("raw recovery mismatch: %d bytes", actual.Len())
	}
}

package gateway

import (
	"context"
	"encoding/json"
	"magterm/internal/engine"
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

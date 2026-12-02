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

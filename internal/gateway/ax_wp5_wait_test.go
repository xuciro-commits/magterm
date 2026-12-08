package gateway

import (
	"fmt"
	"strings"
	"testing"
)

// #26: the one-shot yield hint must also offer the bounded status wait, so a
// long silent task needs no output-polling loop; the ceiling stays 15s.
func TestYieldHintOffersBoundedStatusWaitOnce(t *testing.T) {
	st, wsDir := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "runner")
	d := Local(st, p)
	ctx := v2Context("runner")

	reliabilityCall(t, d, ctx, "exec", map[string]any{"cwd": wsDir, "task": "长静默任务", "command": "true"})
	r1 := reliabilityCall(t, d, ctx, "exec", map[string]any{"cwd": wsDir, "command": "sleep 3", "background": true})
	jobID := extractHeaderToken(r1.Text, "job=")
	if jobID == "" {
		t.Fatalf("no job id:\n%s", r1.Text)
	}
	want := fmt.Sprintf(`until_done=io(id=%q,stream="status",yield_ms=15000)`, jobID)
	if !strings.Contains(r1.Text, want) {
		t.Fatalf("yield hint lacks bounded status wait %s:\n%s", want, r1.Text)
	}
	if !strings.Contains(r1.Text, fmt.Sprintf(`resume=io(id=%q,cursor=0)`, jobID)) {
		t.Fatalf("output resume hint must remain:\n%s", r1.Text)
	}
	io1 := reliabilityCall(t, d, ctx, "io", map[string]any{"id": jobID, "cursor": 0, "yield_ms": 50})
	if strings.Contains(io1.Text, "until_done=") {
		t.Fatalf("hint must be one-shot, repeated on later poll:\n%s", io1.Text)
	}
}

func TestStatusWaitHintNotOfferedForInteractionStream(t *testing.T) {
	rep := ToolReply{Structured: map[string]any{"stream": "interaction"}}
	if got := axStatusWaitIO(rep, "job1"); got != "" {
		t.Fatalf("interaction stream must not get a status wait: %q", got)
	}
	if got := axStatusWaitIO(ToolReply{}, "job1"); got != `io(id="job1",stream="status",yield_ms=15000)` {
		t.Fatalf("unexpected status wait: %q", got)
	}
	remote := ToolReply{Structured: map[string]any{"node": "win1"}}
	if got := axStatusWaitIO(remote, "job1"); got != `io(node="win1",id="job1",stream="status",yield_ms=15000)` {
		t.Fatalf("remote node must be preserved: %q", got)
	}
}

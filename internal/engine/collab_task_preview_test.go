package engine

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestSelfTaskDetailsOptInBoundedAndScoped(t *testing.T) {
	s, _, p, ws := setupAXTestStore(t)
	w := s.TouchWorker(p, CollabTouchInput{SessionKey: "mux_preview", Task: "preview", Cwd: ws})
	other := s.TouchWorker(p, CollabTouchInput{SessionKey: "mux_other_preview", Task: "other", Cwd: ws})
	run := func(cmd string, who string) Job {
		t.Helper()
		j, e := s.Start(p, Spec{Workspace: "ws", Command: cmd})
		if e != nil {
			t.Fatal(e)
		}
		s.BindTaskWorker(j.ID, who, true, ws)
		j, e = s.Wait(context.Background(), p, j.ID, 3000)
		if e != nil || j.State != "succeeded" {
			t.Fatal(j.State, e)
		}
		return j
	}
	j := run("printf 'first\\nsecond\\nthird\\nBearer abcdefghijklmnopqrstuvwxyz0123\\nlast\\n'", w.ID)
	_ = run("printf SIBLING_PRIVATE", other.ID)
	in := CollabReadOnlyIdentityInput{ConvHandle: w.SelfHandle()}
	plain, e := s.InspectSelfContext(p, in)
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(plain)
	if strings.Contains(string(raw), "first") || len(plain.TaskDetails) != 0 {
		t.Fatal(string(raw))
	}
	view, e := s.InspectSelfContextDetails(p, in, true)
	if e != nil || len(view.TaskDetails) != 1 {
		t.Fatal(view.TaskDetails, e)
	}
	d := view.TaskDetails[0]
	if d.ID != j.ID || d.Cwd != j.Cwd || d.TailState != "available" || len(d.Tail) != 3 || d.Tail[0] != "third" || d.Tail[1] != "[REDACTED]" || d.Tail[2] != "last" {
		t.Fatal(d)
	}
	raw, _ = json.Marshal(view)
	if strings.Contains(string(raw), "abcdefghijklmnopqrstuvwxyz0123") || strings.Contains(string(raw), "SIBLING_PRIVATE") {
		t.Fatal(string(raw))
	}
	// A large real output is intentionally not scanned, and binary is omitted.
	big := run("head -c 300000 /dev/zero | tr '\\000' 'x'", w.ID)
	bin := run("printf '\\000\\001'", w.ID)
	details := s.selfTaskDetails(p, w.ID, []string{big.ID, bin.ID}, big.Updated)
	if len(details) != 2 || details[0].TailState != "large_log_use_io" || details[1].TailState != "binary_use_io" {
		t.Fatal(details)
	}
	if e = s.EditClientWithGrants(Admin, p.Name, p.Name, "ws", &ClientGrants{AllowedNodes: []string{"other-node"}}); e != nil {
		t.Fatal(e)
	}
	view, e = s.InspectSelfContextDetails(p, in, true)
	if e != nil || len(view.TaskDetails) != 0 {
		t.Fatal(view.TaskDetails, e)
	}
}

func TestSelfTaskPreviewLegacyUTF8Boundary(t *testing.T) {
	s, _, p, ws := setupAXTestStore(t)
	j, e := s.Start(p, Spec{Workspace: "ws", Command: "printf LEGACY"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Wait(context.Background(), p, j.ID, 3000); e != nil {
		t.Fatal(e)
	}
	_ = os.Remove(s.FrameLogPath(j.ID))
	tail := "\n甲\n乙\n丙\n"
	// 2048-byte suffix starts in the middle of a Chinese rune.
	body := strings.Repeat("中", 1000) + strings.Repeat("x", (2048-len(tail)-1)%3) + tail
	if e = os.WriteFile(s.LegacyLogPath(j.ID), []byte(body), 0600); e != nil {
		t.Fatal(e)
	}
	lines, state := s.selfTaskTail(p, j.ID)
	if state != "partial" || strings.Join(lines, ",") != "甲,乙,丙" {
		t.Fatal(ws, lines, state)
	}
}

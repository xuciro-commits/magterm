package engine

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestWorkerCallViewKeepsDisplayFieldsAndRedactsSecrets(t *testing.T) {
	var rt RouteTrace
	id := rt.Begin("alice", "local", "exec")
	rt.Request(id, json.RawMessage(`{"command":"ls -la","task":"看目录","cwd":"/tmp/x","env":{"TOKEN":"secret"},"stdin":"secret"}`))
	rt.BindAXScope(id, "alice#1", "scope", true, "memo", "add")
	rt.Finish(id, RouteCompletion{Kind: "execute", Response: strings.Repeat("长", 3000), CaptureResponse: true})

	rows := rt.SnapshotWorker("alice", "alice#1")
	if len(rows) != 1 {
		t.Fatalf("want one bound call, got %d", len(rows))
	}
	v := workerCallView(rows[0])
	if v.Task != "看目录" || v.Command != "ls -la" || v.Cwd != "/tmp/x" || v.Tool != "exec" || v.Capability != "memo" || v.Operation != "add" {
		t.Fatalf("display fields lost: %+v", v)
	}
	raw, _ := json.Marshal(v)
	if strings.Contains(string(raw), "secret") {
		t.Fatalf("secrets must never reach the projection: %s", raw)
	}
	if !v.ResponseTruncated || len(v.Response) > workerCallResponseBudget {
		t.Fatalf("response preview must be bounded: truncated=%v len=%d", v.ResponseTruncated, len(v.Response))
	}
}

func TestWorkerCallViewJoinsArgvWhenNoCommand(t *testing.T) {
	var rt RouteTrace
	id := rt.Begin("alice", "local", "exec")
	rt.Request(id, json.RawMessage(`{"argv":["git","status"]}`))
	rt.BindAXScope(id, "alice#1", "scope", true, "", "")
	rows := rt.SnapshotWorker("alice", "alice#1")
	if len(rows) != 1 || workerCallView(rows[0]).Command != "git status" {
		t.Fatalf("argv must be joined: %+v", rows)
	}
}

func TestWorkerCallsDeniesNonAdminAndUnknownWorker(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.WorkerCalls(Principal{Name: "alice"}, "alice#1", 5); err != ErrDenied {
		t.Fatalf("non-admin must be denied, got %v", err)
	}
	if _, err := s.WorkerCalls(Admin, "nobody#9", 5); err != ErrNotFound {
		t.Fatalf("unknown worker must be not found, got %v", err)
	}
}

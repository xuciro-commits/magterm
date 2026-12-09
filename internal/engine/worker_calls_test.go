package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerCallsRedactsSecretsSplitsStreamsAndSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	wsRoot, _ := filepath.EvalSymlinks(t.TempDir())
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "ws", Root: wsRoot}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(Admin, "alice", "ws"); err != nil {
		t.Fatal(err)
	}
	p := Principal{Name: "alice", Workspace: "ws", Grants: DefaultClientGrants()}

	w1, err := s.CheckinWorker(p, "sess-a1", nil, CollabCheckinSpec{StatelessHTTP: true, Role: "前端", Cwd: wsRoot, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := s.CheckinWorker(p, "sess-a2", nil, CollabCheckinSpec{StatelessHTTP: true, Role: "后端", Cwd: wsRoot, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}

	j1, _, err := s.StartWithIdempotency(p, Spec{
		Workspace: "ws",
		Cwd:       wsRoot,
		Command:   "printf 'hello-stdout'; printf 'hello-stderr' >&2; exit 3",
		TimeoutS:  45,
		Env:       map[string]string{"API_TOKEN": "SUPER_SECRET_ENV_99"},
		Stdin:     "SUPER_SECRET_STDIN_99",
	})
	if err != nil {
		t.Fatal(err)
	}
	s.BindTaskWorker(j1.ID, w1.ID, true, wsRoot)
	ym := 4200
	s.RecordTaskCallMeta(j1.ID, w1.ID, "检查构建错误", "拿到退出码与标准错误", &ym)
	if _, err := s.WaitTask(t.Context(), p, j1.ID, "local", 5000); err != nil {
		t.Fatal(err)
	}
	s.RefreshTaskWorker(j1.ID, w1.ID, false, wsRoot)

	// Worker 2 job must never leak into Worker 1's card list.
	j2, _, err := s.StartWithIdempotency(p, Spec{
		Workspace: "ws",
		Cwd:       wsRoot,
		Command:   "printf 'other-worker-output'",
	})
	if err != nil {
		t.Fatal(err)
	}
	s.BindTaskWorker(j2.ID, w2.ID, true, wsRoot)
	_, _ = s.WaitTask(t.Context(), p, j2.ID, "local", 5000)

	cards, err := s.WorkerCalls(Admin, w1.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 1 {
		t.Fatalf("expected 1 card for %s, got %d: %+v", w1.ID, len(cards), cards)
	}
	c := cards[0]
	if c.Task != "检查构建错误" || c.Done != "拿到退出码与标准错误" {
		t.Fatalf("task/done mismatch: %+v", c)
	}
	if c.Node != "local" || c.ID != j1.ID || c.Cwd != wsRoot {
		t.Fatalf("header params mismatch: %+v", c)
	}
	if c.TimeoutS == nil || *c.TimeoutS != 45 || c.YieldMs == nil || *c.YieldMs != 4200 {
		t.Fatalf("timeout/yield mismatch: timeout=%v yield=%v", c.TimeoutS, c.YieldMs)
	}
	if c.ExitCode == nil || *c.ExitCode != 3 || c.State != "failed" || c.Active {
		t.Fatalf("outcome mismatch: %+v", c)
	}
	if c.Stdout != "hello-stdout" || c.Stderr != "hello-stderr" {
		t.Fatalf("streams not cleanly separated: stdout=%q stderr=%q", c.Stdout, c.Stderr)
	}
	rawJSON, _ := json.Marshal(cards)
	if strings.Contains(string(rawJSON), "SUPER_SECRET") || strings.Contains(string(rawJSON), "other-worker-output") {
		t.Fatalf("secret or cross-worker leak in projection: %s", rawJSON)
	}

	// Simulate gateway restart: close store and reopen with empty in-memory RouteTrace.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	afterRestart, err := s2.WorkerCalls(Admin, w1.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterRestart) != 1 {
		t.Fatalf("expected durable card after restart, got %+v", afterRestart)
	}
	ar := afterRestart[0]
	if ar.Task != "检查构建错误" || ar.Done != "拿到退出码与标准错误" || ar.Stdout != "hello-stdout" || ar.Stderr != "hello-stderr" || ar.ExitCode == nil || *ar.ExitCode != 3 {
		t.Fatalf("post-restart card lost metadata or streams: %+v", ar)
	}
	if ar.TimeoutS == nil || *ar.TimeoutS != 45 || ar.YieldMs == nil || *ar.YieldMs != 4200 {
		t.Fatalf("post-restart card lost timeout/yield: %+v", ar)
	}

	if _, err := s2.WorkerCalls(p, w1.ID, 10); err != ErrDenied {
		t.Fatalf("non-admin must be denied, got %v", err)
	}
	if _, err := s2.WorkerCalls(Admin, "unknown#99", 10); err != ErrNotFound {
		t.Fatalf("unknown worker must return ErrNotFound, got %v", err)
	}
	if _, err := s2.WorkerCallOutput(Admin, w1.ID, j2.ID, 0); err != ErrNotFound {
		t.Fatalf("cross-worker output read must be blocked, got %v", err)
	}

	framePath := s2.FrameLogPath(j1.ID)
	if err := os.Rename(framePath, framePath+".fixture"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s2.LegacyLogPath(j1.ID), []byte("old log output"), 0600); err != nil {
		t.Fatal(err)
	}
	legacy, err := s2.WorkerCallOutput(Admin, w1.ID, j1.ID, 4)
	if err != nil || legacy.Stdout != "log output" || legacy.NextCursor != 14 || legacy.More || legacy.State != "failed" ||
		legacy.ExitCode == nil || *legacy.ExitCode != 3 {
		t.Fatalf("legacy cursor or outcome changed: %+v, %v", legacy, err)
	}
}

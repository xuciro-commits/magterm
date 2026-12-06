package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestCollabHandoffTTLPreservesCrossSessionMessagesPast30m(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	wsRoot := t.TempDir()
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: wsRoot}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "agent1", "ws"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "agent2", "ws"); err != nil {
		t.Fatal(err)
	}
	p1 := engine.Principal{Name: "agent1", Workspace: "ws"}
	p2 := engine.Principal{Name: "agent2", Workspace: "ws"}

	w1, err := s.CheckinWorker(p1, "", nil, engine.CollabCheckinSpec{StatelessHTTP: true, Role: "lead", Cwd: wsRoot, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := s.CheckinWorker(p2, "", nil, engine.CollabCheckinSpec{StatelessHTTP: true, Role: "reviewer", Cwd: wsRoot, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetCollabBudget(engine.Admin, w1.ID, w2.ID, 8, 7200); err != nil {
		t.Fatal(err)
	}

	noteMsg, _, err := s.SendCollabMessage(p1, "", engine.CollabSendSpec{
		FromWorker: w1.ID, To: w2.ID, Kind: "note", Body: "ephemeral note",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := noteMsg.ExpiresAt - noteMsg.CreatedAt; got != engine.CollabDefaultTTL.Milliseconds() {
		t.Fatalf("expected note TTL=%dms, got %dms", engine.CollabDefaultTTL.Milliseconds(), got)
	}

	reviewMsg, _, err := s.SendCollabMessage(p1, "", engine.CollabSendSpec{
		FromWorker: w1.ID, To: w2.ID, Kind: "review", Body: "cross-session review handoff",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reviewMsg.ExpiresAt - reviewMsg.CreatedAt; got != engine.CollabHandoffTTL.Milliseconds() {
		t.Fatalf("expected review TTL=%dms, got %dms", engine.CollabHandoffTTL.Milliseconds(), got)
	}

	replyMsg, _, err := s.SendCollabMessage(p2, "", engine.CollabSendSpec{
		FromWorker: w2.ID, ReplyTo: reviewMsg.ID, Body: "cross-session review reply",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := replyMsg.ExpiresAt - replyMsg.CreatedAt; got != engine.CollabHandoffTTL.Milliseconds() {
		t.Fatalf("expected reply TTL=%dms, got %dms", engine.CollabHandoffTTL.Milliseconds(), got)
	}

	multiRes, err := s.SendCollabMessages(p1, "", engine.CollabSendSpec{
		FromWorker: w1.ID, ToWorkers: []string{w2.ID}, Kind: "task", Body: "multi-target task handoff",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := multiRes.Message.ExpiresAt - multiRes.Message.CreatedAt; got != engine.CollabHandoffTTL.Milliseconds() {
		t.Fatalf("expected multi-send task TTL=%dms, got %dms", engine.CollabHandoffTTL.Milliseconds(), got)
	}

	ownerMsg, _, err := s.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{
		To: w1.ID, Body: "owner cross-window instruction",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := ownerMsg.ExpiresAt - ownerMsg.CreatedAt; got != engine.CollabHandoffTTL.Milliseconds() {
		t.Fatalf("expected owner message TTL=%dms, got %dms", engine.CollabHandoffTTL.Milliseconds(), got)
	}

	explicitMsg, _, err := s.SendCollabMessage(p1, "", engine.CollabSendSpec{
		FromWorker: w1.ID, To: w2.ID, Kind: "review", Body: "short-lived review", TTLS: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := explicitMsg.ExpiresAt - explicitMsg.CreatedAt; got != 60_000 {
		t.Fatalf("expected explicit ttl_s=60 to yield 60000ms, got %dms", got)
	}

	// Advance clock by 45 minutes: ephemeral note and 60s override expire, while 24h handoffs remain queued!
	s.RequeueExpiredInflightAt(time.Now().Add(45 * time.Minute).UnixMilli())

	checkState := func(id, want string) {
		t.Helper()
		var st string
		if err := s.DB.QueryRow(`SELECT state FROM collab_messages WHERE id=?`, id).Scan(&st); err != nil {
			t.Fatalf("query %s failed: %v", id, err)
		}
		if st != want {
			t.Fatalf("message %s: expected state=%q after 45m, got %q", id, want, st)
		}
	}
	checkState(noteMsg.ID, "expired")
	checkState(explicitMsg.ID, "expired")
	checkState(reviewMsg.ID, "replied")
	checkState(replyMsg.ID, "queued")
	checkState(multiRes.Message.ID, "queued")
	checkState(ownerMsg.ID, "queued")
}

func TestCollabWakeIsolatesTargetWorkerFromCallerIdentity(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	wsRoot := t.TempDir()
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: wsRoot}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "agent1", "ws"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "agent2", "ws"); err != nil {
		t.Fatal(err)
	}
	p1 := engine.Principal{Name: "agent1", Workspace: "ws"}
	p2 := engine.Principal{Name: "agent2", Workspace: "ws"}

	w1, err := s.CheckinWorker(p1, "", nil, engine.CollabCheckinSpec{StatelessHTTP: true, Role: "caller", Cwd: wsRoot, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := s.CheckinWorker(p2, "", nil, engine.CollabCheckinSpec{StatelessHTTP: true, Role: "dormant-peer", Cwd: wsRoot, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetCollabBudget(engine.Admin, w1.ID, w2.ID, 4, 3600); err != nil {
		t.Fatal(err)
	}

	msg, _, err := s.SendCollabMessage(p1, "", engine.CollabSendSpec{
		FromWorker: w1.ID, To: w2.ID, Kind: "task", Body: "please wake up for review",
	})
	if err != nil {
		t.Fatal(err)
	}

	statelessCtx := engine.WithCollabStatelessHTTP(context.Background())
	rep, err := invokeCollabCapability(statelessCtx, s, p1, "local", ExecArgs{
		Capability: "collab",
		Operation:  "wake",
		Handle:     w1.SelfHandle(),
		Arguments: map[string]any{
			"worker":     w2.ID,
			"message_id": msg.ID,
		},
	}, time.Now())
	if err != nil {
		t.Fatalf("collab/wake failed when caller passed target worker in arguments.worker: %v", err)
	}
	if !strings.Contains(rep.Text, "worker="+w2.ID) || !strings.Contains(rep.Text, "handle="+w1.SelfHandle()) {
		t.Fatalf("expected wake output to target %s while preserving caller handle %s, got:\n%s", w2.ID, w1.SelfHandle(), rep.Text)
	}
	if gotCaller, _ := rep.Structured["worker"].(string); gotCaller != w1.ID {
		t.Fatalf("expected structured caller worker=%s, got %q", w1.ID, gotCaller)
	}
}

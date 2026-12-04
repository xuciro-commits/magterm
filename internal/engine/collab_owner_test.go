package engine

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestOwnerInboxAcknowledgeAwaitingReplyAndSurvival(t *testing.T) {
	s, _, pChat, _ := setupAXTestStore(t)

	wChat := s.TouchWorker(pChat, CollabTouchInput{
		SessionKey: "mux_chat",
		CallMeta:   map[string]any{"openai/session": "https://chatgpt.com/c/77777777-7777-7777-7777-777777777777"},
		Task:       "汇报进度",
	})

	// 1. Agent sends a note and a question to Owner.
	noteMsg, _, err := s.SendCollabMessage(pChat, "", CollabSendSpec{
		FromWorker: wChat.ID,
		To:         "owner",
		Kind:       "note",
		Body:       "v1.2.15 已完成发版构建",
	})
	if err != nil {
		t.Fatal(err)
	}
	qMsg, _, err := s.SendCollabMessage(pChat, "", CollabSendSpec{
		FromWorker: wChat.ID,
		To:         "owner",
		Kind:       "question",
		Body:       "周末停机窗口定在周六还是周日？",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !noteMsg.AckRequired || !qMsg.AckRequired {
		t.Fatalf("expected AckRequired=true on new messages to owner: note=%v q=%v", noteMsg.AckRequired, qMsg.AckRequired)
	}

	// Owner messages must NOT expire or revert to queued even past CollabDefaultTTL!
	s.RequeueExpiredInflightAt(time.Now().Add(24 * time.Hour).UnixMilli())

	// Non-owner cannot inspect or ack owner inbox.
	if _, err := s.InspectOwnerInbox(pChat, OwnerInboxFilter{View: "unacked"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for non-owner InspectOwnerInbox, got %v", err)
	}
	if _, err := s.AcknowledgeOwnerMessages(pChat, []string{noteMsg.ID}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied for non-owner AcknowledgeOwnerMessages, got %v", err)
	}

	// 2. Before Owner checkmarks: OwnerUnacked=2, OwnerAwaitingReply=1.
	snap0, err := s.InspectOwnerInbox(Admin, OwnerInboxFilter{View: "unacked"})
	if err != nil {
		t.Fatal(err)
	}
	if snap0.Counts.OwnerUnacked != 2 || snap0.Counts.OwnerAwaitingReply != 1 || len(snap0.Messages) != 2 {
		t.Fatalf("unexpected initial owner inbox snapshot: %+v", snap0)
	}

	// 3. Owner clicks checkmark on BOTH noteMsg and qMsg -> clears OwnerUnacked to 0,
	//    while qMsg (question) stays in OwnerAwaitingReply=1 until answered or dismissed!
	acked, err := s.AcknowledgeOwnerMessages(Admin, []string{noteMsg.ID, qMsg.ID})
	if err != nil || len(acked) != 2 {
		t.Fatalf("AcknowledgeOwnerMessages got %v err=%v", acked, err)
	}
	snap1, err := s.InspectOwnerInbox(Admin, OwnerInboxFilter{View: "awaiting_reply"})
	if err != nil {
		t.Fatal(err)
	}
	if snap1.Counts.OwnerUnacked != 0 || snap1.Counts.OwnerAwaitingReply != 1 || len(snap1.Messages) != 1 || snap1.Messages[0].ID != qMsg.ID {
		t.Fatalf("expected OwnerUnacked=0 and OwnerAwaitingReply=1 (%s), got %+v", qMsg.ID, snap1)
	}

	// Owner cannot accidentally ack a message addressed to an Agent worker.
	ownerToAgent, _, err := s.SendCollabMessage(Admin, "desktop", CollabSendSpec{
		To:   wChat.ID,
		Kind: "task",
		Body: "请跟进 Runner 排队逻辑",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcknowledgeOwnerMessages(Admin, []string{ownerToAgent.ID}); err == nil {
		t.Fatal("expected error when Owner attempts to ack an Agent-targeted message")
	}

	// Verify agent_pending view tracks unacked/unreplied Owner -> Agent obligations.
	agentSnap, err := s.InspectOwnerInbox(Admin, OwnerInboxFilter{View: "agent_pending"})
	if err != nil {
		t.Fatal(err)
	}
	if agentSnap.Counts.AgentUnackedOwner != 1 || agentSnap.Counts.AgentAwaitingReply != 1 || len(agentSnap.Messages) != 1 {
		t.Fatalf("expected AgentUnackedOwner=1 AgentAwaitingReply=1, got %+v", agentSnap)
	}

	// 4. DismissOwnerPendingReplies resolves qMsg without requiring text reply when handled out-of-band.
	resolved, err := s.DismissOwnerPendingReplies(Admin, []string{qMsg.ID})
	if err != nil || len(resolved) != 1 {
		t.Fatalf("DismissOwnerPendingReplies got %v err=%v", resolved, err)
	}
	snap2, err := s.InspectOwnerInbox(Admin, OwnerInboxFilter{View: "awaiting_reply"})
	if err != nil {
		t.Fatal(err)
	}
	if snap2.Counts.OwnerAwaitingReply != 0 || len(snap2.Messages) != 0 {
		t.Fatalf("expected OwnerAwaitingReply=0 after dismiss, got %+v", snap2)
	}
}

func TestOwnerInboxStablePagination(t *testing.T) {
	s, _, p, _ := setupAXTestStore(t)
	w := s.TouchWorker(p, CollabTouchInput{SessionKey: "mux_pagination", Task: "paging"})
	for i := 0; i < 105; i++ {
		_, _, e := s.SendCollabMessage(p, "", CollabSendSpec{FromWorker: w.ID, To: "owner", Kind: "note", Body: fmt.Sprintf("history-%d", i)})
		if e != nil {
			t.Fatal(e)
		}
	}
	if _, e := s.DB.Exec("UPDATE collab_messages SET created_at=12345"); e != nil {
		t.Fatal(e)
	}
	seen := map[string]bool{}
	before := ""
	for page := 0; page < 3; page++ {
		snap, e := s.InspectOwnerInbox(Admin, OwnerInboxFilter{View: "all", Limit: 50, Before: before})
		if e != nil {
			t.Fatal(e)
		}
		for _, m := range snap.Messages {
			if seen[m.ID] {
				t.Fatalf("duplicate %s", m.ID)
			}
			seen[m.ID] = true
		}
		if page < 2 && (!snap.HasMore || snap.NextCursor == "") {
			t.Fatal("missing continuation")
		}
		before = snap.NextCursor
		if page == 0 {
			if _, _, e = s.SendCollabMessage(p, "", CollabSendSpec{FromWorker: w.ID, To: "owner", Kind: "note", Body: "new message"}); e != nil {
				t.Fatal(e)
			}
		}
		if page == 2 && (snap.HasMore || len(snap.Messages) != 5) {
			t.Fatal("bad last page", snap)
		}
	}
	if len(seen) != 105 {
		t.Fatal(len(seen))
	}
	if _, e := s.InspectOwnerInbox(Admin, OwnerInboxFilter{Before: "invalid"}); e == nil {
		t.Fatal("invalid cursor accepted")
	}
}

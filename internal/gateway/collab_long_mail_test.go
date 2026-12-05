package gateway

import (
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestCollabLongMailLossless(t *testing.T) {
	st, ws := openCollabTestEnv(t)
	pa := reliabilityClient(t, st, "long-alice")
	pb := reliabilityClient(t, st, "long-bob")
	pc := reliabilityClient(t, st, "long-carol")
	da, db, dc := Local(st, pa), Local(st, pb), Local(st, pc)
	ca, cb, cc := v2Context("long-alice"), v2Context("long-bob"), v2Context("long-carol")
	wa := extractHeaderToken(reliabilityCall(t, da, ca, "exec", map[string]any{"cwd": ws, "task": "sender", "command": "true"}).Text, "worker=")
	wb := extractHeaderToken(reliabilityCall(t, db, cb, "exec", map[string]any{"cwd": ws, "task": "receiver", "command": "true"}).Text, "worker=")
	wc := extractHeaderToken(reliabilityCall(t, dc, cc, "exec", map[string]any{"cwd": ws, "task": "receiver2", "command": "true"}).Text, "worker=")
	body := "  \n" + strings.Repeat("真实审查正文 🧪 \n`代码` <tag> &\n", 10000) + "\n  "
	r := reliabilityCall(t, da, ca, "exec", map[string]any{"capability": "collab", "operation": "send", "arguments": map[string]any{"to": wb, "kind": "review", "body": body}})
	m := r.Structured["message"].(engine.CollabMessage)
	if !m.BodyOmitted || m.Body != "" {
		t.Fatal("receipt should identify deferred body")
	}
	stored := reliabilityState(t, st, m.ID)
	if stored.Body != body {
		t.Fatalf("stored body changed: %d != %d", len(stored.Body), len(body))
	}
	r = reliabilityCall(t, db, cb, "exec", map[string]any{"command": "printf OK"})
	if strings.Contains(r.Text, body) || !strings.Contains(r.Text, "inbox") || reliabilityState(t, st, m.ID).State != "queued" {
		t.Fatal("long auto mail unexpectedly consumed or no hint")
	}
	req := map[string]any{"capability": "collab", "operation": "inbox", "arguments": map[string]any{"message_id": m.ID}}
	r = reliabilityCall(t, da, ca, "exec", req)
	if !strings.Contains(r.Text, "direction=outbox") || r.Structured["messages"].([]engine.CollabMessage)[0].Body != body || reliabilityState(t, st, m.ID).State != "queued" {
		t.Fatal("outbox changed message")
	}
	r = reliabilityCall(t, dc, cc, "exec", req)
	if !strings.Contains(r.Text, "not_found") {
		t.Fatal("unauthorized lookup")
	}
	r = reliabilityCall(t, db, cb, "exec", req)
	if r.Structured["messages"].([]engine.CollabMessage)[0].Body != body || !strings.Contains(r.Text, body) {
		t.Fatal("inbox body changed")
	}
	r = reliabilityCall(t, db, cb, "exec", map[string]any{"capability": "collab", "operation": "reply", "arguments": map[string]any{"reply_to": m.ID, "body": body}})
	reply := r.Structured["message"].(engine.CollabMessage)
	if reliabilityState(t, st, reply.ID).Body != body {
		t.Fatal("reply changed")
	}
	res, e := st.SendCollabMessages(engine.Admin, "owner", engine.CollabSendSpec{ToWorkers: []string{wa, wc}, Body: body})
	if e != nil || len(res.Recipients) != 2 {
		t.Fatal(e)
	}
	for _, v := range res.Recipients {
		got, found, err := st.GetCollabMessageByIDAdmin(engine.Admin, v.MessageID)
		if err != nil || !found || got.Body != body {
			t.Fatal("multicast changed", err)
		}
	}
	board, e := st.CollabBoard(engine.Admin, true, 60)
	if e != nil || !board.HasMore || len(board.Messages) == 0 {
		t.Fatal("missing board continuation", e)
	}
	seen := map[string]bool{}
	var stamp int64
	var before string
	for {
		page, more, err := st.ListCollabMessages(engine.Admin, 20, stamp, before)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range page {
			if seen[v.ID] || v.Body != body {
				t.Fatal("pagination duplicate or changed body")
			}
			seen[v.ID] = true
		}
		if !more {
			break
		}
		if len(page) == 0 {
			t.Fatal("empty continuation")
		}
		last := page[len(page)-1]
		stamp, before = last.CreatedAt, last.ID
	}
	if len(seen) != 4 {
		t.Fatal("history omitted", len(seen))
	}
}

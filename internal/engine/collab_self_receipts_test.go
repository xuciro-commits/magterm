package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSelfTerminalReceiptsBoundedAndCurrentGrants(t *testing.T) {
	s, _, p, ws := setupAXTestStore(t)
	w := s.TouchWorker(p, CollabTouchInput{SessionKey: "mux_receipts", Task: "release", Cwd: ws})
	other := s.TouchWorker(p, CollabTouchInput{SessionKey: "mux_other", Task: "other"})
	now := time.Now().UnixMilli()
	for i := 0; i < 7; i++ {
		j, e := s.Start(p, Spec{Workspace: "ws", Command: fmt.Sprintf("printf secret_payload_%d", i)})
		if e != nil {
			t.Fatal(e)
		}
		s.BindTaskWorker(j.ID, w.ID, true, ws)
		j, e = s.Wait(context.Background(), p, j.ID, 3000)
		if e != nil || j.State != "succeeded" {
			t.Fatal(j.State, e)
		}
		// Make ordering deterministic, even when clocks have millisecond resolution.
		if _, e = s.DB.Exec("UPDATE jobs SET updated=? WHERE id=?", now+int64(i), j.ID); e != nil {
			t.Fatal(e)
		}
	}
	insertRPC := func(id, node, wid string, stamp int64) {
		t.Helper()
		if _, e := s.DB.Exec("INSERT INTO mcp_jobs(id,actor,node,capability,operation,revision,request_id,fingerprint,state,created,updated) VALUES(?,?,?,'fixture','read',1,'','','succeeded',?,?)", id, p.Name, node, stamp, stamp); e != nil {
			t.Fatal(e)
		}
		s.BindTaskWorker(id, wid, false, ws)
	}
	insertRPC("mcpjob-denied", "remote-denied", w.ID, now+100)
	insertRPC("mcpjob-other", "local", other.ID, now+101)
	insertRPC("mcpjob-own", "local", w.ID, now+102)
	in := CollabReadOnlyIdentityInput{ConvHandle: w.SelfHandle()}
	snap, e := s.InspectSelfContext(p, in)
	if e != nil {
		t.Fatal(e)
	}
	if len(snap.RecentTerminal) != 5 || !snap.MoreTerminal || snap.RecentTerminal[0].ID != "mcpjob-own" {
		t.Fatal(snap.RecentTerminal, snap.MoreTerminal)
	}
	for _, r := range snap.RecentTerminal {
		if r.ID == "mcpjob-denied" || r.ID == "mcpjob-other" {
			t.Fatal(r)
		}
	}
	raw, _ := json.Marshal(snap.RecentTerminal)
	if strings.Contains(string(raw), "secret_payload") {
		t.Fatal("raw command/output leaked")
	}
	// Revocation immediately hides terminal records, not merely live jobs.
	if e = s.EditClientWithGrants(Admin, p.Name, "chatgpt", "ws", &ClientGrants{AllowedNodes: []string{"different-node"}}); e != nil {
		t.Fatal(e)
	}
	snap, e = s.InspectSelfContext(p, in)
	if e != nil || len(snap.RecentTerminal) != 0 || snap.MoreTerminal {
		t.Fatal(snap.RecentTerminal, e)
	}
}

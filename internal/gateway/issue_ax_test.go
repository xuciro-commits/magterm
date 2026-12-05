package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestIssueAXEndToEndErgonomics(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	a := reliabilityClient(t, st, "a")
	d := Local(st, a)
	ctx := v2Context("a")

	// Establish worker identity for a.
	initRep := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true"})
	aid := extractHeaderToken(initRep.Text, "worker=")
	if aid == "" {
		t.Fatalf("missing worker id: %s", initRep.Text)
	}

	// 1. GitHub-style kind="enhancement" maps to idea + keeps enhancement label.
	createRep, err := d(ctx, "exec", json.RawMessage(`{"capability":"issue","operation":"create","request_id":"ax-enh-1","arguments":{"title":"AX flow test","body":"smooth lifecycle","kind":"enhancement"}}`))
	if err != nil {
		t.Fatalf("issue/create enhancement failed: %v", err)
	}
	if !strings.Contains(createRep.Text, `"kind":"idea"`) || !strings.Contains(createRep.Text, `"enhancement"`) {
		t.Fatalf("expected mapped kind=idea and enhancement label, got: %s", createRep.Text)
	}
	var created struct {
		Issue engine.Memo `json:"issue"`
	}
	if err := json.Unmarshal([]byte(strings.SplitN(createRep.Text, "\n", 2)[1]), &created); err != nil {
		t.Fatal(err)
	}
	seq := created.Issue.Seq
	if seq <= 0 {
		t.Fatalf("expected positive seq, got %d", seq)
	}

	// 2. Owner assigns via bare numeric ID -> sends collab notification + surfaces issues=#N in HUD.
	if _, err := st.UpdateIssue(context.Background(), engine.Admin, fmt.Sprintf("%d", seq), engine.IssuePatch{
		Action:   "assign",
		Assignee: aid,
	}, engine.CollabReadOnlyIdentityInput{}); err != nil {
		t.Fatalf("owner assign bare numeric id failed: %v", err)
	}

	// Next ordinary exec by a receives both the owner assign notification and [ax.hud] issues=#N.
	nextRep := reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "true"})
	if !strings.Contains(nextRep.Text, fmt.Sprintf("Issue #%d", seq)) {
		t.Fatalf("expected owner assign notification for Issue #%d, got:\n%s", seq, nextRep.Text)
	}
	if !strings.Contains(nextRep.Text, fmt.Sprintf("issues=#%d", seq)) {
		t.Fatalf("expected [ax.hud] issues=#%d, got:\n%s", seq, nextRep.Text)
	}

	// A stale principal must not keep seeing the assignment after a workspace
	// change. Restore the fixture grant before continuing the lifecycle.
	if _, err = st.AddWorkspace(engine.Admin, engine.Workspace{Name: "other", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.DB.Exec("UPDATE clients SET workspace=? WHERE name=?", "other", a.Name); err != nil {
		t.Fatal(err)
	}
	w := st.TouchWorker(a, engine.CollabTouchInput{CallMeta: map[string]any{"openai/session": "v2-a"}})
	if hud := st.ComputeWorkerHUD(a, w, nil, ""); len(hud.AssignedIssues) != 0 {
		t.Fatal("stale grant leaked issue number", hud)
	}
	if _, err = st.DB.Exec("UPDATE clients SET workspace=? WHERE name=?", a.Workspace, a.Name); err != nil {
		t.Fatal(err)
	}
	// 3. Intuitive thin aliases: issue/comment accepting body field + #N short ID.
	cmtRaw, _ := json.Marshal(map[string]any{
		"capability": "issue",
		"operation":  "comment",
		"arguments":  map[string]any{"id": fmt.Sprintf("#%d", seq), "body": "comment via body alias"},
	})
	if _, err := d(ctx, "exec", cmtRaw); err != nil {
		t.Fatalf("issue/comment with body alias failed: %v", err)
	}

	// 4. Existing collab/done arguments appends handoff comment automatically.
	doneRaw, _ := json.Marshal(map[string]any{
		"capability": "collab", "operation": "done", "arguments": map[string]any{"summary": "AX ergonomics verified", "issue": fmt.Sprintf("#%d", seq)},
	})
	doneRep, err := d(ctx, "exec", doneRaw)
	if err != nil {
		t.Fatalf("collab/done with issue failed: %v", err)
	}
	if !strings.Contains(doneRep.Text, fmt.Sprintf("issue_commented=#%d", seq)) {
		t.Fatalf("expected issue_commented=#%d in control tail, got:\n%s", seq, doneRep.Text)
	}

	// 5. Thin alias issue/ready with bare numeric ID clears issues=#N from HUD.
	sha := "1234567890abcdef1234567890abcdef12345678"
	readyRaw, _ := json.Marshal(map[string]any{
		"capability": "issue",
		"operation":  "ready",
		"arguments":  map[string]any{"id": fmt.Sprintf("%d", seq), "fix_commit": sha, "evidence": "race green"},
	})
	if _, err := d(ctx, "exec", readyRaw); err != nil {
		t.Fatalf("issue/ready alias failed: %v", err)
	}

	// Verify timeline contains both comment alias and done handoff comment, and HUD no longer nags.
	detail, err := st.GetIssue(context.Background(), engine.Admin, fmt.Sprintf("%d", seq), 0)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Issue.Issue.FixCommit != sha {
		t.Fatalf("expected fix_commit=%s, got %+v", sha, detail.Issue.Issue)
	}
	var sawBodyAlias, sawHandoff bool
	for _, ev := range detail.Events {
		if ev.Action == "comment" && ev.Body == "comment via body alias" {
			sawBodyAlias = true
		}
		if ev.Action == "comment" && strings.Contains(ev.Body, "AX ergonomics verified") {
			sawHandoff = true
		}
	}
	if !sawBodyAlias || !sawHandoff {
		t.Fatalf("missing expected comments in timeline: %+v", detail.Events)
	}

	// Confirm HUD cleared assigned issue once fix_commit is set.
	w = st.TouchWorker(a, engine.CollabTouchInput{CallMeta: map[string]any{"openai/session": "v2-a"}})
	hud := st.ComputeWorkerHUD(a, w, nil, "")
	if len(hud.AssignedIssues) != 0 {
		t.Fatalf("expected HUD AssignedIssues cleared after ready, got %+v", hud.AssignedIssues)
	}
}

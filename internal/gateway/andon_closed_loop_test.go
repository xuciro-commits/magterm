package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestIssueAXNotPlannedRollsBackOnTriageFailure(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	ctx := context.Background()
	obs, _, err := st.RecordAXObservation(engine.Admin, engine.AXSubmitInput{Body: "待处理的现场反馈"})
	if err != nil {
		t.Fatal(err)
	}
	_, issue, _, err := st.PromoteAXObservation(ctx, engine.Admin, obs.ID, engine.MemoAddInput{Title: "联动回滚"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`CREATE TRIGGER reject_triage BEFORE UPDATE OF status ON ax_observations
		WHEN NEW.status='dismissed' BEGIN SELECT RAISE(ABORT, 'triage write failed'); END`); err != nil {
		t.Fatal(err)
	}
	patch := engine.IssuePatch{Action: "close", Reason: "not_planned", Evidence: "人工审阅"}
	if _, err := st.UpdateIssue(ctx, engine.Admin, issue.ID, patch, engine.CollabReadOnlyIdentityInput{}); err == nil {
		t.Fatal("close reported success after the linked write failed")
	}
	read, err := st.GetIssue(ctx, engine.Admin, issue.ID, 0)
	if err != nil || read.Issue.Status != issue.Status || len(read.Events) != 0 ||
		len(read.Observations) != 1 || read.Observations[0].OwnerTriage.Status != "accepted" {
		t.Fatalf("partial close: %+v, %v", read, err)
	}
	if _, err := st.DB.Exec(`DROP TRIGGER reject_triage`); err != nil {
		t.Fatal(err)
	}
	for _, action := range []struct {
		patch engine.IssuePatch
		want  string
	}{{patch, "dismissed"}, {engine.IssuePatch{Action: "review", ReviewState: "approved"}, "accepted"}} {
		if _, err := st.UpdateIssue(ctx, engine.Admin, issue.ID, action.patch, engine.CollabReadOnlyIdentityInput{}); err != nil {
			t.Fatal(err)
		}
		o, err := st.GetIssueObservation(ctx, engine.Admin, obs.ID)
		if err != nil || o.OwnerTriage.Status != action.want {
			t.Fatalf("action %s: %+v, %v", action.patch.Action, o.OwnerTriage, err)
		}
	}
}

func TestAutoAndonClosedLoopAndOwnerOneClickClose(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	a := reliabilityClient(t, st, "a")
	ctx := context.Background()

	// 1. Auto-Andon captures a high-impact friction signal into ax_observations.
	now := time.Now()
	andon := engine.NewAutoAndon(st, engine.AutoAndonConfig{
		SurfaceThreshold: 2,
		Cooldown:         time.Millisecond,
		Now:              func() time.Time { return now },
	})
	andon.Observe(engine.RouteFinishEvent{
		Actor:     a.Name,
		WorkerID:  a.Name + "#1",
		Confirmed: true,
		Node:      "local",
		Tool:      "exec",
		Kind:      "execute",
		State:     "lost",
		Failed:    true,
		Started:   now.UnixMilli(),
		Ended:     now.UnixMilli(),
	})
	if flushed := andon.FlushNow(ctx); flushed != 1 {
		t.Fatalf("expected 1 flushed auto-andon observation, got %d", flushed)
	}

	openList, err := st.ListAXObservations(engine.Admin, engine.AXQueryFilter{Unlinked: true, IssueState: "open"})
	if err != nil || len(openList.Items) != 1 {
		t.Fatalf("expected 1 open unlinked observation, got %+v err=%v", openList, err)
	}
	obs := openList.Items[0]
	if obs.OwnerTriage.Status != "captured" {
		t.Fatalf("expected captured status, got %q", obs.OwnerTriage.Status)
	}

	// 2. Owner promotes the observation into an Issue -> observation becomes accepted & linked.
	promoted, issue, _, err := st.PromoteAXObservation(ctx, engine.Admin, obs.ID, engine.MemoAddInput{
		Title: "修复断连安灯闭环",
		Body:  "现场复验",
	})
	if err != nil {
		t.Fatalf("PromoteAXObservation failed: %v", err)
	}
	if promoted.OwnerTriage.Status != "accepted" || promoted.OwnerTriage.ResolutionRef != issue.ID {
		t.Fatalf("expected accepted + linked to %s, got %+v", issue.ID, promoted.OwnerTriage)
	}

	// 3. Owner assigns Issue to self ("owner") and closes with empty evidence (one-click complete).
	assigned, err := st.UpdateIssue(ctx, engine.Admin, issue.ID, engine.IssuePatch{
		Action:   "assign",
		Assignee: "owner",
	}, engine.CollabReadOnlyIdentityInput{})
	if err != nil || assigned.Issue.Assignee != "owner" {
		t.Fatalf("owner assign failed: %+v err=%v", assigned, err)
	}
	closedIssue, err := st.UpdateIssue(ctx, engine.Admin, issue.ID, engine.IssuePatch{
		Action: "close",
		Reason: "completed",
	}, engine.CollabReadOnlyIdentityInput{})
	if err != nil {
		t.Fatalf("owner one-click close failed: %v", err)
	}
	if closedIssue.Status != "done" || closedIssue.Issue.Evidence == "" {
		t.Fatalf("expected done with default evidence, got %+v", closedIssue)
	}

	// Closing an Issue MUST NOT fabricate field verification: linked observation
	// stays "accepted" until explicit owner re-test marks it "verified".
	obsAfterClose, err := st.GetIssueObservation(ctx, engine.Admin, obs.ID)
	if err != nil {
		t.Fatal(err)
	}
	if obsAfterClose.OwnerTriage.Status != "accepted" {
		t.Fatalf("closing Issue must NOT auto-verify observation without real re-test evidence, got %+v", obsAfterClose.OwnerTriage)
	}

	// 4. Run through the dispatcher and capture its successful execution before attesting.
	retest := Local(st, a)
	retestCtx := v2Context("a-retest")
	reliabilityCall(t, retest, retestCtx, "exec", map[string]any{"command": "true"})
	proof := reliabilityCall(t, retest, retestCtx, "exec", map[string]any{
		"capability": "issue", "operation": "report", "arguments": map[string]any{"body": "同场景复测无断连"},
	})
	verifiedStatus := "verified"
	verifiedNotes := proof.Structured["result"].(map[string]any)["id"].(string) + " 同场景复测通过，无断连"
	obsVerified, err := st.UpdateAXObservationTriage(engine.Admin, obs.ID, engine.AXTriagePatch{
		Status: &verifiedStatus,
		Notes:  &verifiedNotes,
	})
	if err != nil || obsVerified.OwnerTriage.Status != "verified" {
		evidence, _ := st.GetIssueObservation(ctx, engine.Admin, strings.Fields(verifiedNotes)[0])
		t.Fatalf("verification failed: %v, original=%+v, evidence=%+v", err, promoted, evidence)
	}

	// 5. Same friction recurs AFTER verification -> auto-reopens to captured, unlinks resolution_ref,
	// records regressed_from_ref, and resurfaces in open unlinked review queue!
	now = now.Add(31 * 24 * time.Hour)
	st.SweepAXObservations(now.UnixMilli())
	andon.Observe(engine.RouteFinishEvent{
		Actor:     a.Name,
		WorkerID:  a.Name + "#1",
		Confirmed: true,
		Node:      "local",
		Tool:      "exec",
		Kind:      "execute",
		State:     "lost",
		Failed:    true,
		Started:   now.UnixMilli(),
		Ended:     now.UnixMilli(),
	})
	if flushed := andon.FlushNow(ctx); flushed != 1 {
		t.Fatalf("expected 1 flushed regression observation, got %d", flushed)
	}

	st.SweepAXObservations(now.Add(100 * 24 * time.Hour).UnixMilli())
	regList, err := st.ListAXObservations(engine.Admin, engine.AXQueryFilter{Unlinked: true, IssueState: "open"})
	if err != nil || len(regList.Items) != 1 {
		t.Fatalf("expected regressed observation to resurface in open unlinked queue, got %+v err=%v", regList, err)
	}
	regObs := regList.Items[0]
	if regObs.ID != obs.ID || regObs.OwnerTriage.Status != "captured" || regObs.OwnerTriage.ResolutionRef != "" ||
		regObs.OwnerTriage.RegressedFromRef != issue.ID || regObs.OwnerTriage.RegressionCount != 1 {
		t.Fatalf("unexpected regression triage state: %+v", regObs.OwnerTriage)
	}
	if !strings.Contains(regObs.AgentReport.Body, "复发") {
		t.Fatalf("expected regression marker in body, got: %s", regObs.AgentReport.Body)
	}
	var recentDays int
	var first, last int64
	if err := st.DB.QueryRow(`SELECT json_array_length(triage_json,'$.andon_stats.observed_days'),
		json_extract(triage_json,'$.andon_stats.first_seen_at'), json_extract(triage_json,'$.andon_stats.last_seen_at')
		FROM ax_observations WHERE seq=?`, regObs.Seq).Scan(&recentDays, &first, &last); err != nil ||
		recentDays != 1 || first != obs.CreatedAt || last != now.UnixMilli() {
		t.Fatalf("unexpected time evidence: %d recent days, first=%d last=%d: %v", recentDays, first, last, err)
	}

	// 6. Owner closing as duplicate with empty evidence must still require evidence.
	mDup, _, err := st.AddMemo(engine.Admin, engine.MemoAddInput{Title: "dup check"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateIssue(ctx, engine.Admin, mDup.ID, engine.IssuePatch{Action: "close", Reason: "duplicate"}, engine.CollabReadOnlyIdentityInput{}); err == nil {
		t.Fatal("expected duplicate close with empty evidence to fail")
	}

	// 7. AI agent can assign an unassigned Issue to "owner" (for real-device/owner-only work),
	// but cannot assign to another agent or steal an already-assigned Issue.
	d := Local(st, a)
	ctxA := v2Context("a")
	reliabilityCall(t, d, ctxA, "exec", map[string]any{"command": "true"})
	mOwnerTask, _, err := st.AddMemo(a, engine.MemoAddInput{Title: "Windows 真机验收"})
	if err != nil {
		t.Fatal(err)
	}
	idInput := engine.CollabReadOnlyIdentityInput{CallMeta: map[string]any{"openai/session": "v2-a"}}
	routed, err := st.UpdateIssue(ctx, a, mOwnerTask.ID, engine.IssuePatch{Action: "assign", Assignee: "owner"}, idInput)
	if err != nil || routed.Issue.Assignee != "owner" {
		t.Fatalf("expected agent to route unassigned issue to owner, got %+v err=%v", routed, err)
	}
	if _, err := st.UpdateIssue(ctx, a, mOwnerTask.ID, engine.IssuePatch{Action: "assign", Assignee: "b#1"}, idInput); err == nil {
		t.Fatal("agent must not assign issue to another agent")
	}
}

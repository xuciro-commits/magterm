package engine

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Simulate the installed pre-Issues table and restart the same store. Old
// numbers, IDs, contents, scopes, state and AX resolution references survive.
func TestIssueMigrationExistingMemoAndAX(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := s.AddMemo(Admin, MemoAddInput{Title: "legacy issue", Body: "legacy body", Kind: "ops", RequestID: "pre-issue"})
	if err != nil {
		t.Fatal(err)
	}
	obs, _, err := s.RecordAXObservation(Admin, AXSubmitInput{Body: "legacy raw evidence", RequestID: "pre-issue-ax"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.LinkAXObservationIssue(ctx, Admin, obs.ID, old.ID); err != nil {
		t.Fatal(err)
	}
	done := "done"
	if _, err = s.UpdateMemo(Admin, old.ID, MemoUpdateInput{Status: &done}); err != nil {
		t.Fatal(err)
	}
	// Drop only the additive feature schema, yielding the previous production layout.
	if _, err = s.DB.Exec("DROP TABLE issue_events; DROP INDEX memos_assigned_open_seq; DROP INDEX memos_cand_fp_ws; ALTER TABLE memos DROP COLUMN issue_meta"); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d, err := s.GetIssue(ctx, Admin, old.ID, 0)
	if err != nil || d.Issue.Seq != old.Seq || d.Issue.Title != old.Title || d.Issue.Body != old.Body || d.Issue.Status != "done" || len(d.Events) != 0 || len(d.Observations) != 1 || d.Observations[0].ID != obs.ID {
		t.Fatal(d, err)
	}
	if _, err = s.UpdateIssue(ctx, Admin, old.ID, IssuePatch{Action: "reopen"}, CollabReadOnlyIdentityInput{}); err != nil {
		t.Fatal(err)
	}
	d, err = s.GetIssue(ctx, Admin, old.ID, 0)
	if err != nil || d.Issue.Status != "open" || len(d.Events) != 1 {
		t.Fatal(d, err)
	}
	reused, yes, err := s.AddMemo(Admin, MemoAddInput{Title: "legacy issue", Body: "legacy body", Kind: "ops", RequestID: "pre-issue"})
	if err != nil || !yes || reused.ID != old.ID {
		t.Fatal(reused, yes, err)
	}
	// Same old record is the only issue record, not a parallel copy.
	var count int
	if err = s.DB.QueryRow("SELECT count(*) FROM memos").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestIssueCommentHistoryBoundedProjection(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	m, _, err := s.AddMemo(Admin, MemoAddInput{Title: "history test", Labels: []string{"性能", "bridge"}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 105; i++ {
		if _, err = s.UpdateIssue(ctx, Admin, m.ID, IssuePatch{Action: "comment", Comment: strings.Repeat("x", 50)}, CollabReadOnlyIdentityInput{}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.GetIssue(ctx, Admin, m.ID, 0)
	if err != nil || len(page.Events) != 100 || page.NextBefore == 0 {
		t.Fatal(len(page.Events), page.NextBefore, err)
	}
	older, err := s.GetIssue(ctx, Admin, m.ID, page.NextBefore)
	if err != nil || len(older.Events) != 5 || older.NextBefore != 0 {
		t.Fatal(older, err)
	}
	list, err := s.ListMemosContext(ctx, Admin, MemoListFilter{Status: "active", IssueBrief: true, Label: "性能"})
	if err != nil || len(list.Items) != 1 || len(list.Items[0].Issue.Events) != 0 {
		t.Fatal(list, err)
	}
	var raw string
	if err = s.DB.QueryRow("SELECT issue_meta FROM memos WHERE id=?", m.ID).Scan(&raw); err != nil || strings.Contains(raw, "events") || len(raw) > 100 {
		t.Fatal(raw, err)
	}
}

func TestOwnerIssueListSQLProjectionParity(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for i := 0; i < 12; i++ {
		m, _, err := s.AddMemo(Admin, MemoAddInput{Title: fmt.Sprintf("issue %d", i), Body: "detail", Kind: "bug", Labels: []string{"enhancement", "性能"}})
		if err != nil {
			t.Fatal(err)
		}
		if i%3 == 0 {
			if _, err = s.UpdateIssue(ctx, Admin, m.ID, IssuePatch{Action: "claim"}, CollabReadOnlyIdentityInput{}); err != nil {
				t.Fatal(err)
			}
		}
		if i%4 == 0 {
			if _, err = s.UpdateIssue(ctx, Admin, m.ID, IssuePatch{Action: "close", Reason: "completed", Evidence: "verified"}, CollabReadOnlyIdentityInput{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	active, err := s.ListMemos(Admin, MemoListFilter{Status: "active", Limit: 2, IssueBrief: true})
	if err != nil {
		t.Fatal(err)
	}
	count, err := s.OwnerOpenIssueCount(ctx, Admin)
	if err != nil || count != active.Counts["open"]+active.Counts["triaged"] {
		t.Fatalf("open count=%d, list=%v, err=%v", count, active.Counts, err)
	}
	if _, err := s.OwnerOpenIssueCount(ctx, Principal{}); err == nil {
		t.Fatal("unprivileged issue count accepted")
	}
	for _, st := range []string{"active", "closed", "all", "triaged"} {
		for _, label := range []string{"", "enhancement", "性能", "absent"} {
			for _, assignee := range []string{"", "owner"} {
				f := MemoListFilter{Status: st, Label: label, Assignee: assignee, Limit: 2}
				for {
					expected, e := s.ListMemos(Admin, f)
					if e != nil {
						t.Fatal(e)
					}
					for i := range expected.Items {
						expected.Items[i].Body = ""
						expected.Items[i].Issue.Events = nil
					}
					f.IssueBrief = true
					actual, e := s.ListMemos(Admin, f)
					if e != nil || !reflect.DeepEqual(expected, actual) {
						t.Fatalf("filter %+v: expected %+v got %+v err %v", f, expected, actual, e)
					}
					if !actual.HasMore {
						break
					}
					f.BeforeSeq = actual.NextBeforeSeq
					f.IssueBrief = false
				}
			}
		}
	}
}

func TestIssueCandidateIndexMigrationV124(t *testing.T) {
	dir := t.TempDir()
	s, e := Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	old, _, e := s.AddMemo(Admin, MemoAddInput{Title: "existing issue", Body: "retain", Labels: []string{"legacy"}})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.DB.Exec("DROP INDEX memos_cand_fp_ws"); e != nil {
		t.Fatal(e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	got, e := s.GetIssue(context.Background(), Admin, old.ID, 0)
	if e != nil || got.Issue.Body != "retain" || len(got.Issue.Issue.Labels) != 1 || got.Issue.Issue.Labels[0] != "legacy" {
		t.Fatal(got, e)
	}
	in := MemoAddInput{Title: "candidate", CandidateFingerprint: "cmfp_migration_fixture", ReviewState: "pending"}
	a, reused, e := s.AddMemo(Admin, in)
	if e != nil || reused {
		t.Fatal(a, reused, e)
	}
	b, reused, e := s.AddMemo(Admin, in)
	if e != nil || !reused || a.ID != b.ID {
		t.Fatal(b, reused, e)
	}
	var n int
	if e = s.DB.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='memos_cand_fp_ws'").Scan(&n); e != nil || n != 1 {
		t.Fatal(n, e)
	}
}

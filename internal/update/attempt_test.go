package update

import (
	"os"
	"testing"
)

func TestAttemptReceiptSurvivesRestartAndBoundsHistory(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 40; i++ {
		if e := WriteAttempt(dir, AttemptReceipt{From: "1.2.11", Target: "1.2.12", Phase: "rollback", Outcome: "rolled_back", Reason: "health check failed"}); e != nil {
			t.Fatal(e)
		}
	}
	r, e := ReadAttempt(dir)
	if e != nil || r.Outcome != "rolled_back" || r.Target != "1.2.12" {
		t.Fatal(r, e)
	}
	h, e := ReadAttemptHistory(dir)
	if e != nil || len(h) != 32 {
		t.Fatal(len(h), e)
	}
	st, e := os.Stat(attemptPath(dir))
	if e != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, e)
	}
}

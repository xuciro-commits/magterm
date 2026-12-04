package endpoint

import (
	"context"
	"runtime"
	"testing"
	"time"
)

func TestRunnerTimeoutDistinctFromCancelAndUnlimited(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture uses POSIX sleep")
	}
	r := NewRunner(t.TempDir())
	defer r.CloseAll()
	j, e := r.Start(JobSpec{Command: "sleep 3; printf too-late", TimeoutS: 1})
	if e != nil {
		t.Fatal(e)
	}
	r.WaitCompletion(context.Background(), j, 3000)
	if v := j.View(); v.State != "timed_out" {
		t.Fatalf("timeout state=%s", v.State)
	}
	u, e := r.Start(JobSpec{Command: "sleep 1.1; printf ok", TimeoutS: 0})
	if e != nil {
		t.Fatal(e)
	}
	r.WaitCompletion(context.Background(), u, 3000)
	if v := u.View(); v.State != "succeeded" {
		t.Fatalf("unlimited state=%s", v.State)
	}
	c, e := r.Start(JobSpec{Command: "sleep 5", TimeoutS: 4})
	if e != nil {
		t.Fatal(e)
	}
	if e = r.Cancel("owner", c.ID); e != nil {
		t.Fatal(e)
	}
	if v := c.View(); v.State != "cancelled" {
		t.Fatal(v.State)
	}
	time.Sleep(30 * time.Millisecond)
}

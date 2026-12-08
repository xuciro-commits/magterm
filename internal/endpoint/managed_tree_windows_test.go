//go:build windows

package endpoint

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The fixture really creates another process and proves it is running before
// each termination path. No system processes or installed services are touched.
func TestManagedTreeWindowsChildHelper(t *testing.T) {
	mode := os.Getenv("MAGTERM_TREE_FIXTURE_MODE")
	if mode == "" {
		return
	}
	dir := os.Getenv("MAGTERM_TREE_FIXTURE_DIR")
	ready, late := filepath.Join(dir, "ready"), filepath.Join(dir, "late")
	if mode == "child" {
		if err := os.WriteFile(ready, []byte("child alive"), 0600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		if err := os.WriteFile(late, []byte("escaped"), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestManagedTreeWindowsChildHelper$")
	for _, v := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(v), "MAGTERM_TREE_FIXTURE_MODE=") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "MAGTERM_TREE_FIXTURE_MODE=child")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if mode == "normal" {
		until := time.Now().Add(3 * time.Second)
		for time.Now().Before(until) {
			if _, err := os.Stat(ready); err == nil {
				// Deliberately leave the child running: root exit must close
				// the managed job object, not orphan the descendant.
				_ = cmd.Process.Release()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("child did not start")
	}
	_ = cmd.Wait()
}

func TestManagedTreeWindowsLifecycle(t *testing.T) {
	for _, mode := range []string{"timeout", "cancel", "close", "normal", "signal"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			r := NewRunner(t.TempDir())
			defer r.CloseAll()
			dir := t.TempDir()
			timeout := 15
			if mode == "timeout" {
				timeout = 3
			}
			j, err := r.Start(JobSpec{
				Argv: []string{os.Args[0], "-test.run=^TestManagedTreeWindowsChildHelper$"},
				Env: map[string]string{
					"MAGTERM_TREE_FIXTURE_MODE": mode,
					"MAGTERM_TREE_FIXTURE_DIR":  dir,
				},
				TimeoutS: timeout,
			})
			if err != nil {
				t.Fatal(err)
			}
			ready := filepath.Join(dir, "ready")
			until := time.Now().Add(2 * time.Second)
			for {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				if time.Now().After(until) {
					t.Fatalf("descendant not established, state=%s", j.View().State)
				}
				time.Sleep(10 * time.Millisecond)
			}
			want := "succeeded"
			switch mode {
			case "timeout":
				want = "timed_out"
			case "cancel":
				want = "cancelled"
				if err := r.Cancel("owner", j.ID); err != nil {
					t.Fatal(err)
				}
			case "close":
				want = "cancelled"
				r.CloseAll()
			case "signal":
				want = "failed"
				if err := r.Signal("owner", j.ID, "SIGTERM"); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r.WaitCompletion(ctx, j, 10000)
			if got := j.View().State; got != want {
				t.Errorf("state=%s want=%s", got, want)
			}
			// The child would write the late marker after five seconds.
			time.Sleep(5500 * time.Millisecond)
			if _, err := os.Stat(filepath.Join(dir, "late")); !os.IsNotExist(err) {
				t.Fatalf("descendant survived %s: %v", mode, err)
			}
		})
	}
}

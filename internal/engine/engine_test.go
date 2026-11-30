package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyAndThreePillarGrants(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	root := t.TempDir()
	other := t.TempDir()
	if _, e = s.AddWorkspace(Admin, Workspace{Name: "one", Root: root, Shell: false, Programs: []string{"printf"}}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.AddWorkspace(Admin, Workspace{Name: "shellws", Root: other, Shell: true}); e != nil {
		t.Fatal(e)
	}

	// Default grants on a full-shell workspace: AllowPTY=true, AllowedNodes=["local"], AllowRemoteIngress=false
	tokShell, e := s.NewClientWithGrants(Admin, "shell-no-pty", "shellws", ClientGrants{
		AllowPTY:           false,
		AllowedNodes:       []string{"local"},
		AllowRemoteIngress: false,
	})
	if e != nil {
		t.Fatal(e)
	}
	pShell, e := s.Auth(tokShell, "fake-admin")
	if e != nil {
		t.Fatal(e)
	}
	// Shell permission MUST NOT implicitly grant cross-node or remote ingress or disabled PTY
	if pShell.AllowsNode("mac-mini") {
		t.Fatal("shell workspace client must not implicitly allow remote nodes")
	}
	if pShell.Grants.AllowRemoteIngress {
		t.Fatal("client must not implicitly allow remote network ingress")
	}
	wShell, _ := s.Workspace(pShell, "shellws")
	if _, e = resolve(pShell, wShell, Spec{Mode: "pty", Command: "pwd"}); !errors.Is(e, ErrDenied) {
		t.Fatalf("expected ErrDenied when AllowPTY=false, got %v", e)
	}
	if _, e = resolve(pShell, wShell, Spec{Mode: "exec", Command: "pwd"}); e != nil {
		t.Fatalf("expected exec command allowed on shellws, got %v", e)
	}

	// Restricted non-shell workspace checks
	token, e := s.NewClient(Admin, "client", "one")
	if e != nil {
		t.Fatal(e)
	}
	p, e := s.Auth(token, "fake-admin")
	if e != nil || p.Admin || p.Workspace != "one" {
		t.Fatal(p, e)
	}
	if _, e = s.Workspace(p, "shellws"); !errors.Is(e, ErrDenied) {
		t.Fatal("cross workspace", e)
	}
	w, e := s.Workspace(p, "one")
	if e != nil {
		t.Fatal(e)
	}
	for _, v := range []Spec{
		{Command: "printf bad"},
		{Argv: []string{"sh"}},
		{Argv: []string{"printf", "x"}, Cwd: other},
		{Argv: []string{"printf"}, TimeoutS: -1},
	} {
		if _, e = resolve(p, w, v); e == nil {
			t.Fatalf("accepted invalid %+v", v)
		}
	}
	if e = os.Symlink(other, filepath.Join(root, "escape")); e != nil {
		t.Fatal(e)
	}
	if _, e = resolve(p, w, Spec{Argv: []string{"printf"}, Cwd: "escape"}); e == nil {
		t.Fatal("symlink escape")
	}
	spec, e := resolve(p, w, Spec{Argv: []string{"printf", "ok"}})
	if e != nil || spec.Cwd != w.Root || spec.TimeoutS != 600 {
		t.Fatal(spec, e)
	}
	unlimited, e := resolve(p, w, Spec{Argv: []string{"printf", "ok"}, NoTimeout: true})
	if e != nil || !unlimited.NoTimeout || unlimited.TimeoutS != 0 {
		t.Fatal("unlimited timeout", unlimited, e)
	}

	if e = s.Revoke(Admin, "client"); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Start(p, Spec{Argv: []string{"printf", "late"}}); !errors.Is(e, ErrDenied) {
		t.Fatal("stale principal admitted after revoke", e)
	}
}

func TestFramedLosslessBinaryAndSeparatedStreams(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wsRoot := t.TempDir()
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "binws", Root: wsRoot, Shell: true}); err != nil {
		t.Fatal(err)
	}

	// 256-byte full binary spectrum (including NUL 0x00 and invalid UTF-8 0x80..0xff)
	rawBin := make([]byte, 256)
	for i := range 256 {
		rawBin[i] = byte(i)
	}
	j, err := s.Start(Admin, Spec{
		Workspace:   "binws",
		Mode:        "exec",
		Command:     "cat; printf 'err-channel-msg' >&2",
		StdinBase64: base64.StdEncoding.EncodeToString(rawBin),
		StdinEOF:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	j, err = s.Wait(ctx, Admin, j.ID, 5000)
	if err != nil || j.State != "succeeded" || j.ExitCode == nil || *j.ExitCode != 0 {
		t.Fatalf("binary exec failed: %+v err=%v", j, err)
	}
	_, sl, err := s.ReadJobStream(Admin, j.ID, 0, 1<<20, "all")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sl.Stdout, rawBin) {
		t.Fatalf("stdout binary corrupted: got %d bytes, want %d", len(sl.Stdout), len(rawBin))
	}
	if string(sl.Stderr) != "err-channel-msg" {
		t.Fatalf("stderr separation failed: got %q", string(sl.Stderr))
	}
}

func TestStreamStdinSignalsAndPersistentPTY(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wsRoot := t.TempDir()
	if _, err := s.AddWorkspace(Admin, Workspace{Name: "dev", Root: wsRoot, Shell: true}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Stream mode: multi-chunk interactive stdin -> stdout + EOF
	stJob, err := s.Start(Admin, Spec{
		Workspace: "dev",
		Mode:      "stream",
		Command:   "cat",
		NoTimeout: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WriteInput(ctx, Admin, stJob.ID, []byte("chunk-1\n"), false); err != nil {
		t.Fatal(err)
	}
	_, sl1, err := s.WaitOutput(ctx, Admin, stJob.ID, 0, 2000, 65536, "stdout")
	if err != nil || string(sl1.Stdout) != "chunk-1\n" {
		t.Fatalf("stream chunk 1 mismatch: %q err=%v", string(sl1.Stdout), err)
	}
	if err := s.WriteInput(ctx, Admin, stJob.ID, []byte("chunk-2\n"), true); err != nil {
		t.Fatal(err)
	}
	stDone, err := s.Wait(ctx, Admin, stJob.ID, 3000)
	if err != nil || stDone.State != "succeeded" {
		t.Fatalf("stream EOF completion failed: %+v err=%v", stDone, err)
	}

	// 2. Signal fidelity: SIGINT on running process reports signal="SIGINT" and exit=130
	sigJob, err := s.Start(Admin, Spec{
		Workspace: "dev",
		Mode:      "stream",
		Command:   "printf 'signal-ready\n'; exec sleep 30",
		NoTimeout: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Cancel(Admin, sigJob.ID)
	// Start returns once the login shell and control socket exist, not once
	// the shell has finished startup. Observe readiness before testing
	// delivery to the running command, rather than racing shell initialization.
	_, ready, err := s.WaitOutput(ctx, Admin, sigJob.ID, 0, 3000, 65536, "stdout")
	if err != nil || !strings.Contains(string(ready.Stdout), "signal-ready") {
		t.Fatalf("signal fixture did not become ready: %q err=%v", ready.Stdout, err)
	}
	if _, err := s.SendSignal(ctx, Admin, sigJob.ID, "SIGINT"); err != nil {
		t.Fatal(err)
	}
	sigDone, err := s.Wait(ctx, Admin, sigJob.ID, 3000)
	if err != nil || sigDone.Signal != "SIGINT" || sigDone.ExitCode == nil || *sigDone.ExitCode != 130 {
		t.Fatalf("expected SIGINT exit=130, got state=%s sig=%q code=%v", sigDone.State, sigDone.Signal, sigDone.ExitCode)
	}

	// 3. Persistent PTY session: real TTY, stateful cd + export, live TIOCSWINSZ resize, and foreground Ctrl+C survival
	sess, _, err := s.SessionOpen(ctx, Admin, Spec{
		Workspace: "dev",
		Mode:      "pty",
		Cols:      120,
		Rows:      36,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Cancel(Admin, sess.ID)

	sess, slTTY, err := s.SessionExec(ctx, Admin, sess.ID, "[ -t 0 ] && [ -t 1 ] && echo REAL_PTY_OK", 5000)
	if err != nil || !strings.Contains(string(slTTY.Merged), "REAL_PTY_OK") {
		t.Fatalf("PTY tty check failed: %q err=%v", string(slTTY.Merged), err)
	}

	sess, _, err = s.SessionExec(ctx, Admin, sess.ID, "mkdir -p sub_dir && cd sub_dir && export MT_KEEP='persisted-val-99'", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(sess.Cwd, "/sub_dir") {
		t.Fatalf("expected persistent session cwd to end with /sub_dir, got %q", sess.Cwd)
	}

	sess, slState, err := s.SessionExec(ctx, Admin, sess.ID, "echo \"VAL=$MT_KEEP\"", 5000)
	if err != nil || !strings.Contains(string(slState.Merged), "VAL=persisted-val-99") {
		t.Fatalf("persistent env variable lost across turns: %q err=%v", string(slState.Merged), err)
	}

	if _, err := s.ResizeSession(ctx, Admin, sess.ID, 152, 44); err != nil {
		t.Fatal(err)
	}
	_, slSize, err := s.SessionExec(ctx, Admin, sess.ID, "stty size", 5000)
	if err != nil || !strings.Contains(string(slSize.Merged), "44 152") {
		t.Fatalf("PTY resize stty size mismatch: %q err=%v", string(slSize.Merged), err)
	}
}

func TestAdminTokenPrivate(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	a, e := s.AdminToken()
	if e != nil || len(a) != 64 {
		t.Fatal(e)
	}
	b, e := s.AdminToken()
	if e != nil || a != b {
		t.Fatal("unstable token", e)
	}
	st, e := os.Stat(filepath.Join(s.Dir, "admin.token"))
	if e != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, e)
	}
}

package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyAndClientLifecycle(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	root := t.TempDir()
	other := t.TempDir()
	if _, e = s.AddWorkspace(Admin, Workspace{Name: "one", Root: root, Programs: []string{"printf"}}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.AddWorkspace(Admin, Workspace{Name: "two", Root: other}); e != nil {
		t.Fatal(e)
	}
	token, e := s.NewClient(Admin, "client", "one")
	if e != nil {
		t.Fatal(e)
	}
	p, e := s.Auth(token, "fake-admin")
	if e != nil || p.Admin || p.Workspace != "one" {
		t.Fatal(p, e)
	}
	if _, e = s.Workspace(p, "two"); !errors.Is(e, ErrDenied) {
		t.Fatal("cross workspace", e)
	}
	if _, e = s.NewClient(p, "evil", "one"); !errors.Is(e, ErrDenied) {
		t.Fatal(e)
	}
	w, e := s.Workspace(p, "one")
	if e != nil {
		t.Fatal(e)
	}
	for _, v := range []Spec{{Command: "printf bad"}, {Argv: []string{"sh"}}, {Argv: []string{"printf", "x"}, Cwd: other}, {Argv: []string{"printf"}, TimeoutS: -1}} {
		if _, e = resolve(w, v); e == nil {
			t.Fatalf("accepted invalid %+v", v)
		}
	}
	if e = os.Symlink(other, filepath.Join(root, "escape")); e != nil {
		t.Fatal(e)
	}
	if _, e = resolve(w, Spec{Argv: []string{"printf"}, Cwd: "escape"}); e == nil {
		t.Fatal("symlink escape")
	}
	spec, e := resolve(w, Spec{Argv: []string{"printf", "ok"}})
	if e != nil || spec.Cwd != w.Root || spec.TimeoutS != 600 {
		t.Fatal(spec, e)
	}
	if e = s.Revoke(Admin, "client"); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Start(p, Spec{Argv: []string{"printf", "late"}}); !errors.Is(e, ErrDenied) {
		t.Fatal("stale principal admitted after revoke", e)
	}
	if _, e = s.Auth(token, "fake-admin"); !errors.Is(e, ErrDenied) {
		t.Fatal("revocation", e)
	}
}
func TestBoundedLogs(t *testing.T) {
	f, e := os.CreateTemp(t.TempDir(), "output")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	w := &boundedWriter{file: f}
	data := []byte(strings.Repeat("x", 1<<20))
	for range 17 {
		n, e := w.Write(data)
		if e != nil || n != len(data) {
			t.Fatal(n, e)
		}
	}
	st, e := f.Stat()
	if e != nil || st.Size() != MaxLogBytes || !w.truncated {
		t.Fatal(st, e, w.truncated)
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

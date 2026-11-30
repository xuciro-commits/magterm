package engine

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLocalSessionLifecycle(t *testing.T) {
	dir := t.TempDir()
	s, e := Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { s.Close() }()
	if _, e = s.AddWorkspace(Admin, Workspace{Name: "ws", Root: t.TempDir(), Programs: []string{"printf"}}); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"gemini", "claude"} {
		if _, e = s.CreateLocalClient(Admin, name, "ws", name); e != nil {
			t.Fatal(e)
		}
	}
	p := Principal{Name: "gemini", Workspace: "ws"}
	q := Principal{Name: "claude", Workspace: "ws"}
	a, b := strings.Repeat("a", 32), strings.Repeat("b", 32)
	check := func(name, state string, count, jobs int) {
		t.Helper()
		cs, e := s.LocalClients(Admin)
		if e != nil {
			t.Fatal(e)
		}
		for _, c := range cs {
			if c.Name == name {
				if c.State != state || c.SessionCount != count || c.ActiveJobs != jobs {
					t.Fatalf("%s want %s/%d/%d, got %+v", name, state, count, jobs, c)
				}
				return
			}
		}
		t.Fatal("client missing", name)
	}
	check("gemini", "awaiting", 0, 0)
	if e = s.LocalSeen(p); e != nil {
		t.Fatal(e)
	}
	check("gemini", "disconnected", 0, 0) // Legacy adapters do not prove liveness.
	if e = s.LocalHeartbeat(Admin, a); !errors.Is(e, ErrDenied) {
		t.Fatal("admin lease", e)
	}
	if e = s.LocalHeartbeat(p, "bad"); !errors.Is(e, ErrDenied) {
		t.Fatal("malformed id", e)
	}
	if e = s.LocalHeartbeat(p, a); e != nil {
		t.Fatal(e)
	}
	if e = s.LocalHeartbeat(p, b); e != nil {
		t.Fatal(e)
	}
	check("gemini", "connected", 2, 0)
	if e = s.LocalDisconnect(q, a); e != nil {
		t.Fatal(e)
	}
	check("gemini", "connected", 2, 0)
	if e = s.LocalDisconnect(p, a); e != nil {
		t.Fatal(e)
	}
	check("gemini", "connected", 1, 0)
	if e = s.LocalHeartbeat(p, a); !errors.Is(e, ErrDenied) {
		t.Fatal("closed session resurrected", e)
	}
	now := time.Now().UnixMilli()
	id := strings.Repeat("c", 32)
	if _, e = s.DB.Exec("INSERT INTO jobs(id,workspace,actor,spec,state,created,updated) VALUES(?,?,?,?,?,?,?)", id, "ws", "gemini", "{}", "running", now, now); e != nil {
		t.Fatal(e)
	}
	check("gemini", "running", 1, 1)
	// Reopen the existing store; fresh leases persist across daemon restart.
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	check("gemini", "running", 1, 1)
	if _, e = s.DB.Exec("UPDATE jobs SET state='succeeded' WHERE id=?", id); e != nil {
		t.Fatal(e)
	}
	check("gemini", "connected", 1, 0)
	if _, e = s.DB.Exec("UPDATE local_sessions SET last_seen=? WHERE name=? AND id=?", time.Now().Add(-LocalSessionTTL-time.Second).UnixMilli(), p.Name, b); e != nil {
		t.Fatal(e)
	}
	// The closed session must not mask a newer lease that has expired.
	if _, e = s.DB.Exec("UPDATE local_sessions SET closed_at=1,last_seen=1 WHERE name=? AND id=?", p.Name, a); e != nil {
		t.Fatal(e)
	}
	check("gemini", "disconnected", 0, 0)
	if cs, e := s.LocalClients(Admin); e != nil {
		t.Fatal(e)
	} else {
		for _, c := range cs {
			if c.Name == "gemini" && !strings.Contains(c.StatusMessage, "心跳超时") {
				t.Fatalf("expired lease should report timeout detail, got %q", c.StatusMessage)
			}
		}
	}
	if e = s.LocalHeartbeat(p, b); e != nil {
		t.Fatal(e)
	}
	check("gemini", "connected", 1, 0)
	if e = s.LocalDisconnect(p, b); e != nil {
		t.Fatal(e)
	}
	check("gemini", "disconnected", 0, 0)
	// A lost registration response cannot leave a closed lease resurrectable.
	c := strings.Repeat("d", 32)
	if e = s.LocalDisconnect(p, c); e != nil {
		t.Fatal(e)
	}
	if e = s.LocalHeartbeat(p, c); !errors.Is(e, ErrDenied) {
		t.Fatal("late registration", e)
	}
	if e = s.Revoke(Admin, p.Name); e != nil {
		t.Fatal(e)
	}
	check("gemini", "revoked", 0, 0)
	if e = s.LocalHeartbeat(p, b); !errors.Is(e, ErrDenied) {
		t.Fatal("revoked lease", e)
	}
	if e = s.ArchiveClient(Admin, p.Name); e != nil {
		t.Fatal(e)
	}
	var n int
	if e = s.DB.QueryRow("SELECT count(*) FROM local_sessions WHERE name=?", p.Name).Scan(&n); e != nil || n != 0 {
		t.Fatal(n, e)
	}
}

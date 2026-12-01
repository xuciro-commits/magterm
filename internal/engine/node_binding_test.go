package engine

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestCallbackTransportNeverFollowsReusedName(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	claim := func(secret string) Node {
		v, e := s.CreateDeviceInvite(Admin, "reused", "device", "terminal")
		if e != nil {
			t.Fatal(e)
		}
		if _, e = s.ClaimDevice(v.Name, v.Code, secret, v.Role); e != nil {
			t.Fatal(e)
		}
		n, e := s.Node(v.Name)
		if e != nil {
			t.Fatal(e)
		}
		return n
	}
	old := claim(strings.Repeat("a", 64))
	client := s.NodeHTTPClient(old, time.Second)
	if e = s.DeleteNode(Admin, old.Name); e != nil {
		t.Fatal(e)
	}
	fresh := claim(strings.Repeat("a", 64))
	if key, e := s.CallbackIdentity(fresh.Name, strings.Repeat("a", 64)); e != nil || key != fresh.Identity {
		t.Fatal("callback broker not bound to registration identity", e)
	}
	if fresh.Identity == old.Identity {
		t.Fatal("reused identity")
	}
	req, _ := http.NewRequest("GET", "http://callback/api/v1/runtime", nil)
	// Old transport must fail before delivering to the new binding, not wait for a worker.
	start := time.Now()
	if _, e = client.Do(req); e == nil || time.Since(start) > 500*time.Millisecond {
		t.Fatal("stale transport not rejected promptly", e)
	}
}

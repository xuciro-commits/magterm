package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAssistancePolicyAndExpiry(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	policy := AssistancePolicy{Lifetime: "timed", DurationSec: 3600}
	inv, e := s.CreateDeviceInvitePolicy(Admin, "assist-test", "test", "terminal", policy)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.CreateDeviceInvitePolicy(Admin, "bad-gateway", "bad", "gateway", policy); e == nil {
		t.Fatal("temporary gateway accepted")
	}
	secret := strings.Repeat("b", 64)
	if _, e = s.ClaimDevice(inv.Name, inv.Code, secret, inv.Role); !errors.Is(e, ErrDenied) {
		t.Fatal("legacy claim accepted", e)
	}
	if _, e = s.ClaimDevicePolicy(inv.Name, inv.Code, secret, inv.Role, AssistancePolicy{Lifetime: "timed", DurationSec: 7200}); !errors.Is(e, ErrDenied) {
		t.Fatal("extended duration accepted", e)
	}
	if _, e = s.ClaimDevicePolicy(inv.Name, inv.Code, secret, inv.Role, policy); e != nil {
		t.Fatal(e)
	}
	n, e := s.Node(inv.Name)
	if e != nil || n.Lifetime != "timed" || n.AssistUntil < time.Now().Add(59*time.Minute).UnixMilli() {
		t.Fatal(n, e)
	}
	if _, e = s.CallbackIdentity(inv.Name, secret); e != nil {
		t.Fatal(e)
	}
	if _, e = s.DB.Exec("UPDATE callback_peers SET assist_until=? WHERE name=?", time.Now().Add(-time.Second).UnixMilli(), inv.Name); e != nil {
		t.Fatal(e)
	}
	if _, e = s.CallbackIdentity(inv.Name, secret); !errors.Is(e, ErrDenied) {
		t.Fatal("expired ingress accepted", e)
	}
	req, _ := http.NewRequestWithContext(context.Background(), "GET", "http://callback/api/v1/runtime", nil)
	if _, e = s.NodeHTTPClient(n, time.Second).Do(req); e == nil {
		t.Fatal("expired execution route accepted")
	}
	if e = s.SweepAssistance(time.Now().UnixMilli()); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Node(inv.Name); !errors.Is(e, ErrNotFound) {
		t.Fatal("expired node retained", e)
	}
	// Legacy persistent invitations remain unlimited and cannot be removed by a temporary leave.
	old, e := s.CreateDeviceInvite(Admin, "old", "old", "terminal")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.ClaimDevice(old.Name, old.Code, secret, old.Role); e != nil {
		t.Fatal(e)
	}
	oldID, e := s.CallbackIdentity(old.Name, secret)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.EndAssistance(old.Name, oldID); !errors.Is(e, ErrDenied) {
		t.Fatal("persistent leave unexpectedly accepted", e)
	}
	if e = s.SweepAssistance(time.Now().Add(48 * time.Hour).UnixMilli()); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Node(old.Name); e != nil {
		t.Fatal("persistent node swept", e)
	}
}

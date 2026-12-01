package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestWizardInvitePathAndCancellation(t *testing.T) {
	store, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	tok, e := store.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	hub := httptest.NewServer(NewScopedMCPHandler(store, "http://127.0.0.1"))
	defer hub.Close()
	app := httptest.NewServer(Server{Store: store, AdminToken: tok}.Handler())
	defer app.Close()
	// An explicit path cannot be replaced by a different configured carrier.
	s := Server{Store: store}
	if addr, e := s.invitationCarrier("direct", "https://fixture.invalid"); e != nil || addr != "" {
		t.Fatal(addr, e)
	}
	if _, e = s.invitationCarrier("relay", ""); e == nil {
		t.Fatal("missing relay accepted")
	}
	// Real API dispatch, with a deliberately unusable default relay. The
	// explicit direct route must not contact it or generate a relay bundle.
	if e = os.WriteFile(filepath.Join(store.Dir, "device-relay"), []byte("http://127.0.0.1:1"), 0600); e != nil {
		t.Fatal(e)
	}
	request := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, e := http.NewRequest(method, app.URL+path, strings.NewReader(body))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		r, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer r.Body.Close()
		var v map[string]any
		if e = json.NewDecoder(r.Body).Decode(&v); e != nil {
			t.Fatal(e)
		}
		return r.StatusCode, v
	}
	status, created := request("POST", "/api/v1/device-invites", `{"name":"wizard-direct","label":"直连","role":"terminal","transport":"direct","hub":"`+hub.URL+`"}`)
	if status != 200 || strings.Contains(created["command"].(string), "mtr_") {
		t.Fatal(status)
	}
	token, _ := created["invitation"].(string)
	v, err := DecodeInvitation(token, time.Now())
	if err != nil || v.Hub != hub.URL || v.Name != "wizard-direct" || v.Code != created["code"] {
		t.Fatal("unified invitation missing or mismatched", err)
	}
	if created["revision"] == nil || created["revision"] == created["code"] {
		t.Fatal("missing independent invite revision")
	}
	pending, e := store.DeviceInvites(engine.Admin)
	if e != nil || len(pending) != 1 || pending[0].Revision != created["revision"] || pending[0].Code != "" {
		t.Fatal("pending revision mismatch", e)
	}
	body, _ := json.Marshal(map[string]any{"code": created["code"]})
	status, cancelled := request("DELETE", "/api/v1/device-invites/wizard-direct", string(body))
	if status != 200 || cancelled["revoked"] != true || cancelled["registered"] != false {
		t.Fatal(status, cancelled)
	}
	status, _ = request("POST", "/api/v1/device-invites", `{"name":"bad-mix","role":"terminal","transport":"relay","hub":"`+hub.URL+`"}`)
	if status == 200 {
		t.Fatal("ambiguous carrier accepted")
	}
	// Cancellation binds the exact invitation; a renewed code must survive.
	old, e := store.CreateDeviceInvite(engine.Admin, "wizard-target", "fixture", "terminal")
	if e != nil {
		t.Fatal(e)
	}
	renewed, e := store.CreateDeviceInvite(engine.Admin, old.Name, "fixture", "terminal")
	if e != nil {
		t.Fatal(e)
	}
	if old.Revision == renewed.Revision {
		t.Fatal("renewal retains revision")
	}
	if _, e = store.CancelPendingInvite(engine.Admin, old.Name, old.Code); e == nil {
		t.Fatal("cancelled replacement invitation")
	}
	if registered, e := store.CancelPendingInvite(engine.Admin, renewed.Name, renewed.Code); e != nil || registered {
		t.Fatal(registered, e)
	}
	if _, e = store.ClaimDevice(renewed.Name, renewed.Code, strings.Repeat("a", 64), "terminal"); e != engine.ErrDenied {
		t.Fatal("cancelled code accepted", e)
	}
	claimed, e := store.CreateDeviceInvite(engine.Admin, "wizard-claimed", "fixture", "terminal")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = store.ClaimDevice(claimed.Name, claimed.Code, strings.Repeat("b", 64), "terminal"); e != nil {
		t.Fatal(e)
	}
	if registered, e := store.CancelPendingInvite(engine.Admin, claimed.Name, claimed.Code); e != nil || !registered {
		t.Fatal("claim race not recognized", registered, e)
	}
	if _, e = store.Node(claimed.Name); e != nil {
		t.Fatal("registered node was removed", e)
	}
}

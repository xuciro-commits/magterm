package gateway

import (
	"net/http/httptest"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestOwnerInboxHTTPReceiptAndReplySeparation(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "ownerbox")
	d, ctx := Local(s, p), v2Context("ownerbox")
	reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "inbox fixture"}})
	note, _, e := s.SendCollabMessage(p, "", engine.CollabSendSpec{FromWorker: "ownerbox#1", To: "owner", Kind: "note", Body: "FYI"})
	if e != nil {
		t.Fatal(e)
	}
	q, _, e := s.SendCollabMessage(p, "", engine.CollabSendSpec{FromWorker: "ownerbox#1", To: "owner", Kind: "question", Body: "needs answer"})
	if e != nil {
		t.Fatal(e)
	}
	admin, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	agent, e := s.NewClientWithGrants(engine.Admin, "ownerboxother", "main", engine.DefaultClientGrants())
	if e != nil {
		t.Fatal(e)
	}
	h := Server{Store: s, AdminToken: admin}.Handler()
	base := "/api/v1/collab/owner-inbox"
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "http://127.0.0.1:18780"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out
	}
	payload := func(ids ...string) string { return `{"message_ids":["` + strings.Join(ids, `","`) + `"]}` }
	if r := call("GET", base, agent, ""); r.Code != 403 {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("POST", base+"/ack", agent, payload(q.ID)); r.Code != 403 {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("GET", base+"?view=unacked", admin, ""); r.Code != 200 || !strings.Contains(r.Body.String(), `"owner_unacked":2`) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("POST", base+"/ack", admin, payload(note.ID, q.ID)); r.Code != 200 {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("GET", base+"?view=awaiting_reply", admin, ""); r.Code != 200 || !strings.Contains(r.Body.String(), q.ID) || strings.Contains(r.Body.String(), note.ID) || !strings.Contains(r.Body.String(), `"owner_unacked":0`) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("POST", base+"/resolve", admin, payload(note.ID)); r.Code != 400 {
		t.Fatal("note incorrectly marked replied", r.Code, r.Body.String())
	}
	if r := call("POST", base+"/resolve", admin, payload(q.ID)); r.Code != 200 {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("GET", base+"?view=replied", admin, ""); r.Code != 200 || !strings.Contains(r.Body.String(), "owner:resolved") || !strings.Contains(r.Body.String(), `"owner_awaiting_reply":0`) {
		t.Fatal(r.Code, r.Body.String())
	}
}

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestOwnerWakeHumanStopBoundary(t *testing.T) {
	st, _, _, _, bid := lifecycleFixture(t)
	if _, e := st.SetCollabLocator(engine.Admin, bid, "chatgpt-web", "https://chatgpt.com/c/12345678-abcd-1234-abcd-123456789abc", true); e != nil {
		t.Fatal(e)
	}
	f := &fakeResumeAdapter{entered: make(chan struct{}), verifyGate: make(chan struct{})}
	st.RegisterCollabResumeAdapter("chatgpt-web", f)
	tok, e := st.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	h := Server{Store: st, AdminToken: tok}.Handler()
	makeMessage := func() string {
		m, _, e := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: bid, Kind: "steer", Body: "wake fixture"})
		if e != nil {
			t.Fatal(e)
		}
		return m.ID
	}
	call := func(id string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]string{"worker": bid, "message_id": id})
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18780/api/v1/collab/wake", strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	id := makeMessage()
	if _, e = ControlHumanGate(st, "stop"); e != nil {
		t.Fatal(e)
	}
	// An already-stopped gate must reject before verifier/adapter work.
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- call(id) }()
	select {
	case w := <-done:
		if w.Code == 200 || !strings.Contains(w.Body.String(), `"effect":"none"`) {
			t.Fatal(w.Code, w.Body.String())
		}
	case <-f.entered:
		close(f.verifyGate)
		<-done
		t.Fatal("stopped owner HTTP wake reached adapter")
	case <-time.After(time.Second):
		t.Fatal("stopped wake did not return")
	}
	if f.verifies.Load() != 0 {
		t.Fatal("stopped request verified")
	}
	if _, e = ControlHumanGate(st, "allow"); e != nil {
		t.Fatal(e)
	}
	go func() { done <- call(id) }()
	select {
	case <-f.entered:
	case <-time.After(time.Second):
		t.Fatal("verify not entered")
	}
	if _, e = ControlHumanGate(st, "stop"); e != nil {
		t.Fatal(e)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		close(f.verifyGate)
		<-done
		t.Fatal("stop failed to cancel in-flight owner wake")
	}
	if f.resumes.Load() != 0 {
		t.Fatal("stopped wake dispatched")
	}
	if m := reliabilityState(t, st, id); m.State != "queued" {
		t.Fatal("pending message lost", m)
	}
	// Clearing stop is explicit; the queued request is still available.
	if _, e = ControlHumanGate(st, "allow"); e != nil {
		t.Fatal(e)
	}
	close(f.verifyGate)
	r, e := st.WakeCollabConversation(context.Background(), engine.Admin, "", bid, id)
	if e != nil || r.State != "wake_dispatched" || f.resumes.Load() != 1 {
		t.Fatal(r, e)
	}
}

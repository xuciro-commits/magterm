package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestConsoleDeltaAcrossStoreCommitsAndHumanAnswers(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "fixture", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	tok, e := s.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	client, e := s.NewClient(engine.Admin, "fixture-agent", "fixture")
	if e != nil {
		t.Fatal(e)
	}
	h := httptest.NewServer(Server{Store: s, AdminToken: tok}.Handler())
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	open := func(token string) *http.Response {
		t.Helper()
		r, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.URL+"/api/v1/integrations/status/events?console=1", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		res, e := http.DefaultClient.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		return res
	}
	denied := open(client)
	denied.Body.Close()
	if denied.StatusCode != 403 {
		t.Fatal("non-admin console projection exposed")
	}
	first := open(tok)
	defer first.Body.Close()
	second := open(tok)
	defer second.Body.Close()
	scan := func(r *http.Response) *bufio.Scanner {
		q := bufio.NewScanner(r.Body)
		q.Buffer(make([]byte, 4096), 2<<20)
		return q
	}
	a, b := scan(first), scan(second)
	next := func(q *bufio.Scanner, want string) map[string]json.RawMessage {
		t.Helper()
		event := ""
		for q.Scan() {
			line := q.Text()
			if name, ok := strings.CutPrefix(line, "event: "); ok {
				event = name
				continue
			}
			raw, ok := strings.CutPrefix(line, "data: ")
			if !ok || event != "console" {
				continue
			}
			var frame struct {
				Sections map[string]json.RawMessage `json:"sections"`
			}
			if e := json.Unmarshal([]byte(raw), &frame); e != nil {
				t.Fatal(e)
			}
			if _, ok = frame.Sections[want]; ok {
				return frame.Sections
			}
		}
		t.Fatal("missing console section", want, q.Err())
		return nil
	}
	for _, q := range []*bufio.Scanner{a, b} {
		state := next(q, "jobs")
		if len(state) != 4 || string(state["asks"]) != "[]" {
			t.Fatalf("incomplete initial snapshot: %v", state)
		}
	}
	// A separately opened Store simulates the independent worker connection.
	worker, e := engine.OpenWorker(s.Dir)
	if e != nil {
		t.Fatal(e)
	}
	defer worker.Close()
	if _, e = worker.AddWorkspace(engine.Admin, engine.Workspace{Name: "newfixture", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	for _, q := range []*bufio.Scanner{a, b} {
		delta := next(q, "workspaces")
		if len(delta) != 1 || !strings.Contains(string(delta["workspaces"]), "newfixture") {
			t.Fatal("workspace delta not isolated")
		}
	}
	actor, e := s.Auth(client, tok)
	if e != nil {
		t.Fatal(e)
	}
	_, ask, _, e := s.StartHumanAsk(actor, engine.HumanAskSpec{Node: "local", Kind: "ask", Prompt: "fixture prompt", AllowInput: true})
	if e != nil {
		t.Fatal(e)
	}
	for _, q := range []*bufio.Scanner{a, b} {
		delta := next(q, "asks")
		if !strings.Contains(string(delta["asks"]), ask.JobID) {
			t.Fatal("ask missing")
		}
	}
	if _, won, e := ResolveHumanAsk(s, ask.JobID, true, "fixture answer", "console"); e != nil || !won {
		t.Fatalf("answer: %v", e)
	}
	for _, q := range []*bufio.Scanner{a, b} {
		if delta := next(q, "asks"); string(delta["asks"]) != "[]" {
			t.Fatal("resolved ask remained")
		}
	}
	// File-only gate change must arrive even without a DB write.
	if e = SaveGateStatusToDir(s.Dir, HumanGateStatus{Paused: true}); e != nil {
		t.Fatal(e)
	}
	for _, q := range []*bufio.Scanner{a, b} {
		if delta := next(q, "gate"); !strings.Contains(string(delta["gate"]), `"paused":true`) {
			t.Fatal("file-backed gate not refreshed")
		}
	}
	t.Log("two SSE clients: initial snapshot, external SQLite commit delta, human answer, file-backed gate; non-admin denied")
}

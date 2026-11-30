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
	"magterm/internal/mcp"
)

func TestConnectionEventStream(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir(), Shell: true})
	if e != nil {
		t.Fatal(e)
	}
	admin, _ := s.AdminToken()
	client, e := s.NewClient(engine.Admin, "observer", "test")
	if e != nil {
		t.Fatal(e)
	}
	h := httptest.NewServer(Server{Store: s, AdminToken: admin}.Handler())
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	request := func(token string) *http.Response {
		t.Helper()
		r, _ := http.NewRequestWithContext(ctx, "GET", h.URL+"/api/v1/integrations/status/events", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		res, e := http.DefaultClient.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		return res
	}
	denied := request(client)
	denied.Body.Close()
	if denied.StatusCode != 403 {
		t.Fatal(denied.StatusCode)
	}
	res := request(admin)
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	scan := bufio.NewScanner(res.Body)
	next := func() ConnectionSnapshot {
		t.Helper()
		for scan.Scan() {
			if raw, ok := strings.CutPrefix(scan.Text(), "data: "); ok {
				var v ConnectionSnapshot
				if e := json.Unmarshal([]byte(raw), &v); e != nil {
					t.Fatal(e)
				}
				return v
			}
		}
		t.Fatal("no snapshot", scan.Err())
		return ConnectionSnapshot{}
	}
	if x := next(); x.Observations["observer"].LastCallAt != 0 {
		t.Fatal("unexpected proof")
	}
	r := NewRemote(h.URL, client)
	srv := ObserveMCP(NewMCP(r.Dispatch), r.ObserveMCP)
	a, b := mcp.NewInMemoryTransports()
	ss, e := srv.Connect(ctx, a, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ss.Close()
	cs, e := mcp.NewClient(nil, nil).Connect(ctx, b, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer cs.Close()
	if _, e = cs.ListTools(ctx, nil); e != nil {
		t.Fatal(e)
	}
	if got := s.MCP.Get("observer").CatalogHash; got != ProtocolCatalogHash(false) {
		t.Fatal("catalog observation mismatch", got)
	}
	r.ObserveMCP(ctx, "tools/call", false)
	if x := next(); x.Observations["observer"].LastCallAt == 0 {
		t.Fatal("missing change event")
	}
}

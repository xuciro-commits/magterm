package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir()})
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
	if got := s.MCP.Get("observer").CatalogHash; got != ProtocolCatalogHash() {
		t.Fatal("catalog observation mismatch", got)
	}
	r.ObserveMCP(ctx, "tools/call", false)
	if x := next(); x.Observations["observer"].LastCallAt == 0 {
		t.Fatal("missing change event")
	}
}

func TestThreeConsoleStreamsShareRelayWatcher(t *testing.T) {
	var calls, active, peak atomic.Int32
	entered := make(chan struct{}, 8)
	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/agents-watch" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		if r.URL.Query().Get("since_rev") == "0" {
			write(w, 200, map[string]any{"rev": 1, "agents": []any{}})
			return
		}
		count := active.Add(1)
		for old := peak.Load(); count > old && !peak.CompareAndSwap(old, count); old = peak.Load() {
		}
		defer active.Add(-1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer relayServer.Close()
	st, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	if e = st.SetRelayAddress(relayServer.URL); e != nil {
		t.Fatal(e)
	}
	tok, e := st.AdminToken()
	if e != nil {
		t.Fatal(e)
	}
	h := httptest.NewServer(Server{Store: st, AdminToken: tok}.Handler())
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	var closes []context.CancelFunc
	for i := 0; i < 3; i++ {
		c, stop := context.WithCancel(ctx)
		closes = append(closes, stop)
		req, _ := http.NewRequestWithContext(c, http.MethodGet, h.URL+"/api/v1/integrations/status/events", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatal(res.StatusCode)
		}
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("watch did not begin")
	}
	time.Sleep(250 * time.Millisecond)
	if peak.Load() != 1 || active.Load() != 1 || calls.Load() != 2 {
		t.Fatalf("duplicated watch: peak=%d active=%d calls=%d", peak.Load(), active.Load(), calls.Load())
	}
	closes[0]()
	closes[1]()
	time.Sleep(50 * time.Millisecond)
	if active.Load() != 1 {
		t.Fatal("remaining console lost watcher")
	}
	closes[2]()
	for active.Load() != 0 {
		select {
		case <-ctx.Done():
			t.Fatal("last console left watcher running")
		case <-time.After(5 * time.Millisecond):
		}
	}
	t.Log("3 actual SSE clients: one upstream long poll; final disconnect cancels it")
}

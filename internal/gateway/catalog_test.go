package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

func decodeCatalogPage(t *testing.T, reply ToolReply) catalogPage {
	t.Helper()
	var p catalogPage
	found := false
	for _, line := range strings.Split(reply.Text, "\n") {
		if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &p) == nil && p.Items != nil {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("catalog page missing: %s", reply.Text)
	}
	if len(reply.Text) > catalogPageBudget {
		t.Fatalf("page exceeds budget: %d", len(reply.Text))
	}
	return p
}

func TestCatalogRankingPagingAndBudget(t *testing.T) {
	items := []catalogItem{
		{Kind: "help", ID: "collab.reply", Title: "Reply to a message", Terms: "回复 回信 消息"},
		{Kind: "builtin", ID: "browser", Title: "Browser", Terms: "浏览器 网页 表单"},
		{Kind: "skill", ID: "xlsx", Title: "Excel", Terms: "读取和修改 Excel 表格"},
	}
	if got := catalogRank(items, "如何回复消息"); len(got) == 0 || got[0].ID != "collab.reply" {
		t.Fatal(got)
	}
	if got := catalogRank(items, "编辑Excel表格"); len(got) == 0 || got[0].ID != "xlsx" {
		t.Fatal(got)
	}
	if got := catalogRank(items, "impossible-nonsense"); len(got) != 0 {
		t.Fatal(got)
	}
	for i := 0; i < 80; i++ {
		items = append(items, catalogItem{Kind: "skill", ID: fmt.Sprintf("skill:%03d", i), Title: "fixture", Summary: strings.Repeat("测", 120)})
	}
	ranked := catalogRank(items, "")
	r := catalogRequest{}
	seen := map[string]bool{}
	for {
		p, e := catalogPaginate(r, ranked, map[string]int{"skill": 81}, "complete", 0)
		if e != nil {
			t.Fatal(e)
		}
		if len(p.Items) > 5 || len(p.Items) == 0 {
			t.Fatal(p)
		}
		b, _ := json.Marshal(p)
		if len(b) > catalogPageBudget {
			t.Fatal(len(b))
		}
		for _, v := range p.Items {
			if seen[v.ID] {
				t.Fatal("duplicate", v.ID)
			}
			seen[v.ID] = true
		}
		if p.NextCursor == "" {
			break
		}
		r.Cursor = p.NextCursor
	}
	if len(seen) != len(items) {
		t.Fatal(len(seen), len(items))
	}
	r.Cursor = "bogus"
	if _, e := catalogPaginate(r, ranked, nil, "complete", 0); e == nil {
		t.Fatal("accepted bogus cursor")
	}
	r = catalogRequest{Limit: 2}
	first, e := catalogPaginate(r, ranked, nil, "complete", 0)
	if e != nil {
		t.Fatal(e)
	}
	r.Cursor = first.NextCursor
	r.Query = "changed"
	if _, e = catalogPaginate(r, ranked, nil, "complete", 0); e == nil {
		t.Fatal("accepted cursor for another query")
	}
}

func TestCatalogAccessAndLazyDiscovery(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	for _, n := range []string{"first", "second"} {
		if _, e = s.NewClient(engine.Admin, n, "test"); e != nil {
			t.Fatal(e)
		}
	}
	p := engine.Principal{Name: "first", Workspace: "test"}
	other := engine.Principal{Name: "second", Workspace: "test"}
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	srv, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "fixture", Command: bin, Args: []string{"-test.run=^TestLibraryMCPHelper$", "--", "magterm-mcp-fixture"}})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityBinding(engine.Admin, srv.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityGrant(engine.Admin, "first", srv.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	sk, e := s.ImportSkill(engine.Admin, engine.SkillImport{Folder: "xlsx-test", Files: map[string][]byte{"SKILL.md": []byte("---\nname: xlsx-test\ndescription: 编辑 Excel 表格\n---\nSENTINEL_PRIVATE_SKILL_BODY\n")}})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetSkillEnabled(engine.Admin, sk, true); e != nil {
		t.Fatal(e)
	}
	if e = s.SetSkillGrant(engine.Admin, sk, "first", true); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	run := func(pr engine.Principal, r catalogRequest) ToolReply {
		t.Helper()
		v, e := catalogDispatch(ctx, s, pr, r)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	reply := run(p, catalogRequest{Action: "search", Kind: "mcp"})
	page := decodeCatalogPage(t, reply)
	if len(page.Items) != 1 || page.Items[0].ID != catalogID("mcp", srv.ID) || strings.Contains(reply.Text, bin) {
		t.Fatal(reply)
	}
	if len(s.CapabilityRuntime.Snapshot()) != 0 {
		t.Fatal("empty search started upstream process")
	}
	hidden := decodeCatalogPage(t, run(other, catalogRequest{Action: "search", Kind: "mcp"}))
	if len(hidden.Items) != 0 {
		t.Fatal(hidden)
	}
	if _, e = catalogDispatch(ctx, s, other, catalogRequest{Action: "inspect", ID: catalogID("mcp", srv.ID)}); e == nil {
		t.Fatal("ungranted inspect")
	}
	skill := run(p, catalogRequest{Action: "search", Kind: "skill", Query: "Excel 表格"})
	sp := decodeCatalogPage(t, skill)
	if len(sp.Items) != 1 || strings.Contains(skill.Text, "SENTINEL_PRIVATE_SKILL_BODY") {
		t.Fatal(skill)
	}
	if strings.Contains(run(p, catalogRequest{Action: "inspect", ID: sp.Items[0].ID}).Text, "SENTINEL_PRIVATE_SKILL_BODY") {
		t.Fatal("loaded body")
	}
	if len(decodeCatalogPage(t, run(other, catalogRequest{Action: "search", Kind: "skill", Query: "Excel 表格"})).Items) != 0 {
		t.Fatal("ungranted skill")
	}
	found := decodeCatalogPage(t, run(p, catalogRequest{Action: "search", Kind: "tool", Query: "echo"}))
	if len(found.Items) != 1 || found.Items[0].ID != catalogID("tool", srv.ID, "echo") || found.Coverage != "complete" {
		t.Fatal(found)
	}
	detail := run(p, catalogRequest{Action: "inspect", ID: found.Items[0].ID})
	if !strings.Contains(detail.Text, "inputSchema") {
		t.Fatal(detail)
	}
	if e = s.SetCapabilityGrant(engine.Admin, "first", srv.ID, "local", false); e != nil {
		t.Fatal(e)
	}
	if _, e = catalogDispatch(ctx, s, p, catalogRequest{Action: "inspect", ID: found.Items[0].ID}); e == nil {
		t.Fatal("revoked tool inspect")
	}
	if len(decodeCatalogPage(t, run(p, catalogRequest{Action: "search", Kind: "tool", Query: "echo"})).Items) != 0 {
		t.Fatal("revoked tool in search")
	}
	if e = s.SetSkillGrant(engine.Admin, sk, "first", false); e != nil {
		t.Fatal(e)
	}
	if _, e = catalogDispatch(ctx, s, p, catalogRequest{Action: "inspect", ID: sp.Items[0].ID}); e == nil {
		t.Fatal("revoked skill inspect")
	}
}

func TestCatalogColdPartialNoBackgroundJob(t *testing.T) {
	// This fixture owns its store, listeners and child processes.
	t.Parallel()
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	srv, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "slow-fixture", Command: "/bin/sh", Args: []string{"-c", "sleep 30"}})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityBinding(engine.Admin, srv.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	start := time.Now()
	r, e := catalogDispatch(context.Background(), s, engine.Admin, catalogRequest{Action: "search", Kind: "tool", Query: "missing"})
	if e != nil {
		t.Fatal(e)
	}
	p := decodeCatalogPage(t, r)
	if p.Coverage != "partial" || p.Unexpanded != 1 || len(p.Items) != 0 {
		t.Fatal(p)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("cold search too slow: %v", elapsed)
	}
}

func TestCatalogWireAndLegacyFallback(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	srv := NewMCPWithWall(Local(s, engine.Admin), nil, "DO_NOT_EXPOSE_THIS_RESOURCE")
	a, b := mcp.NewInMemoryTransports()
	ss, e := srv.Connect(ctx, a, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer ss.Close()
	cs, e := mcp.NewClient(&mcp.Implementation{Name: "legacy-catalog", Version: "1"}, nil).Connect(ctx, b, &mcp.ClientSessionOptions{ProtocolVersion: "2025-03-26"})
	if e != nil {
		t.Fatal(e)
	}
	defer cs.Close()
	list, e := cs.ListTools(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	if len(list.Tools) != 5 || mcp.ToolCatalogHash(list.Tools) != ProtocolCatalogHash() {
		t.Fatal("fixed catalog mismatch")
	}
	instructions := cs.InitializeResult().Instructions
	if strings.Contains(instructions, "DO_NOT_EXPOSE") || len(instructions) > 600 {
		t.Fatal(instructions)
	}
	call := func(name string, args map[string]any) ToolReply {
		t.Helper()
		r, e := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if e != nil || r.IsError {
			t.Fatal(r, e)
		}
		return ToolReply{Text: r.Content[0].(*mcp.TextContent).Text}
	}
	old := call("exec", map[string]any{"capability": "catalog", "operation": "search", "arguments": map[string]any{"query": "回复消息", "kind": "help"}})
	modern := call("nodes", map[string]any{"action": "search", "query": "回复消息", "kind": "help"})
	if old.Text != modern.Text {
		t.Fatal("legacy/new result mismatch", old, modern)
	}
	p := decodeCatalogPage(t, old)
	if len(p.Items) == 0 || p.Items[0].ID != "collab.reply" {
		t.Fatal(p)
	}
	r := call("exec", map[string]any{"capability": "catalog", "operation": "inspect", "arguments": map[string]any{"id": "collab.reply"}})
	if !strings.Contains(r.Text, `operation="reply"`) {
		t.Fatal(r)
	}
	if len(s.CapabilityRuntime.Snapshot()) != 0 {
		t.Fatal("help search launched upstream process")
	}
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "wire", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	r = call("exec", map[string]any{"command": "printf direct-ok", "workspace": "wire"})
	if !strings.Contains(r.Text, "direct-ok") {
		t.Fatal(r)
	}
	t.Logf("initialize instructions %d bytes; search result %d bytes", len(instructions), len(old.Text))
}

func TestCatalogServerInspectBounded(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	server, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "many-tools", Command: bin, Args: []string{"-test.run=^TestCatalogManyToolsHelper$", "--", "catalog-many-tools-fixture"}})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityBinding(engine.Admin, server.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req := catalogRequest{Action: "inspect", ID: catalogID("mcp", server.ID)}
	seen := map[string]bool{}
	for i := 0; i < 30; i++ {
		r, e := catalogDispatch(ctx, s, engine.Admin, req)
		if e != nil {
			t.Fatal(e)
		}
		page := decodeCatalogPage(t, r)
		if len(page.Items) > 5 || strings.Contains(r.Text, "inputSchema") {
			t.Fatal("unbounded listing", page)
		}
		for _, v := range page.Items {
			if seen[v.ID] {
				t.Fatal("duplicate", v.ID)
			}
			seen[v.ID] = true
		}
		if page.NextCursor == "" {
			if page.Coverage != "complete" {
				t.Fatal(page)
			}
			break
		}
		req.Cursor = page.NextCursor
	}
	if len(seen) != 80 {
		t.Fatal("lost tools", len(seen))
	}
}

func TestCatalogManyToolsHelper(t *testing.T) {
	if os.Args[len(os.Args)-1] != "catalog-many-tools-fixture" {
		return
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "many-tools", Version: "1"}, nil)
	for i := 0; i < 80; i++ {
		mcp.AddTool(s, &mcp.Tool{Name: fmt.Sprintf("tool_%02d", i), Description: strings.Repeat("tool help ", 50)}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{}, nil, nil
		})
	}
	if e := s.Run(context.Background(), &mcp.StdioTransport{}); e != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestCatalogBroadcastDiscovery(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "axprobe")
	d := Local(s, p)
	ctx := v2Context("axprobe")
	for _, q := range []string{"broadcast", "多人", "群发"} {
		r := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "search", "query": q, "kind": "help", "limit": 5})
		if !strings.Contains(r.Text, "collab.broadcast") {
			t.Fatalf("query %q: %s", q, r.Text)
		}
	}
	r := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "id": "collab.broadcast"})
	if !strings.Contains(r.Text, `"to":"*"`) || !strings.Contains(r.Text, "cwd:") {
		t.Fatal(r.Text)
	}
}

func TestCatalogOperationShortestPath(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "axprobe")
	ctx := v2Context("axprobe")
	d := Local(s, p)
	srv, err := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "cold", Command: "/bin/sh", Args: []string{"-c", "sleep 30"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetCapabilityBinding(engine.Admin, srv.ID, "local", true); err != nil {
		t.Fatal(err)
	}
	if err = s.SetCapabilityGrant(engine.Admin, p.Name, srv.ID, "local", true); err != nil {
		t.Fatal(err)
	}
	for _, h := range catalogHelp {
		if h.key == "" || h.title == "" || helpItem(helpIndex()[h.key]).Call == "" {
			t.Fatalf("incomplete operation %q", h.key)
		}
	}
	rep := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "search", "query": "memo.add"})
	page := decodeCatalogPage(t, rep)
	if page.Scope != "exact" || len(page.Items) != 1 || page.Items[0].ID != "memo.add" || !strings.Contains(page.Items[0].Call, "operation=\"add\"") {
		t.Fatal(page)
	}
	if len(s.CapabilityRuntime.Snapshot()) != 0 {
		t.Fatal("exact lookup launched cold MCP")
	}
	var workers int
	if err = s.DB.QueryRow("SELECT COUNT(*) FROM collab_workers WHERE actor=?", p.Name).Scan(&workers); err != nil || workers != 0 {
		t.Fatalf("pure discovery registered work: %d %v", workers, err)
	}
	reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "lookup"}})
	var before, after int64
	worker := p.Name + "#1"
	if err = s.DB.QueryRow("SELECT call_seq FROM collab_workers WHERE id=?", worker).Scan(&before); err != nil {
		t.Fatal(err)
	}
	msg, _, err := s.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: worker, Kind: "question", Body: "UNREAD_LOOKUP_PROBE"})
	if err != nil {
		t.Fatal(err)
	}
	rep = reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "search", "query": "memo.add"})
	if strings.Contains(rep.Text, "UNREAD_LOOKUP_PROBE") {
		t.Fatal("lookup consumed mail")
	}
	if err = s.DB.QueryRow("SELECT call_seq FROM collab_workers WHERE id=?", worker).Scan(&after); err != nil || before != after {
		t.Fatalf("lookup advanced worker %d to %d: %v", before, after, err)
	}
	if state := reliabilityState(t, s, msg.ID).State; state != "queued" {
		t.Fatal(state)
	}
}

func TestCatalogRareThirdServerAndWarmSchema(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	type fixture struct{ id, tool string }
	var servers []fixture
	for i, tool := range []string{"zzrarealpha", "zzrarebeta", "zzraregamma"} {
		v, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: fmt.Sprintf("fixture-%d", i), Command: bin, Args: []string{"-test.run=^TestCatalogRareFixture$", "--", "rare-fixture", tool}})
		if e != nil {
			t.Fatal(e)
		}
		if e = s.SetCapabilityBinding(engine.Admin, v.ID, "local", true); e != nil {
			t.Fatal(e)
		}
		servers = append(servers, fixture{v.ID, tool})
	}
	sort.Slice(servers, func(i, j int) bool { return servers[i].id < servers[j].id })
	target := servers[2]
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		start := time.Now()
		rep, e := catalogDispatch(ctx, s, engine.Admin, catalogRequest{Action: "search", Kind: "tool", Query: target.tool})
		if e != nil {
			t.Fatal(e)
		}
		page := decodeCatalogPage(t, rep)
		if len(page.Items) != 1 || page.Items[0].ID != catalogID("tool", target.id, target.tool) || len(page.Items[0].Schema) == 0 || page.Coverage != "complete" {
			t.Fatalf("blind spot or missing schema: %+v", page)
		}
		t.Logf("search %d %v", i+1, time.Since(start))
	}
}

func TestCatalogRareFixture(t *testing.T) {
	if len(os.Args) < 2 || os.Args[len(os.Args)-2] != "rare-fixture" {
		return
	}
	name := os.Args[len(os.Args)-1]
	srv := mcp.NewServer(&mcp.Implementation{Name: "rare-fixture", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: "rare operation"}, func(context.Context, *mcp.CallToolRequest, struct {
		Value string `json:"value"`
	}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	if e := srv.Run(context.Background(), &mcp.StdioTransport{}); e != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestCatalogOwnerPendingHintWithoutClaim(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "hint-probe")
	d := Local(st, p)
	ctx := v2Context("hint-probe")
	reliabilityCall(t, d, ctx, "exec", map[string]any{"task": "hint fixture", "command": "true"})
	m, _, err := st.SendCollabMessage(engine.Admin, "owner", engine.CollabSendSpec{To: "hint-probe#1", Kind: "steer", Body: "owner private test"})
	if err != nil {
		t.Fatal(err)
	}
	r := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "search", "query": "memo.add"})
	decodeCatalogPage(t, r)
	if !strings.Contains(r.Text, "owner_mail_pending=true") || strings.Contains(r.Text, m.Body) {
		t.Fatal(r.Text)
	}
	if got := reliabilityState(t, st, m.ID); got.State != "queued" {
		t.Fatal(got)
	}
	other := reliabilityCall(t, d, v2Context("hint-other"), "nodes", map[string]any{"action": "search", "query": "memo.add"})
	if strings.Contains(other.Text, "owner_mail_pending") {
		t.Fatal("owner hint leaked to unresolved sibling")
	}
	r = reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "inbox"})
	if !strings.Contains(r.Text, m.Body) {
		t.Fatal(r.Text)
	}
}

func TestCatalogProjectionRespectsLiveBindingAndGrant(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.NewClient(engine.Admin, "fixture", "test"); e != nil {
		t.Fatal(e)
	}
	p := engine.Principal{Name: "fixture", Workspace: "test"}
	for i := 0; i < 12; i++ {
		v, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: fmt.Sprintf("projection-%02d", i), Command: "echo", Args: []string{"PRIVATE_SENTINEL"}, Env: map[string]string{"PRIVATE": "PRIVATE_SENTINEL"}})
		if e != nil {
			t.Fatal(e)
		}
		if i%3 != 0 {
			if e = s.SetCapabilityBinding(engine.Admin, v.ID, "local", true); e != nil {
				t.Fatal(e)
			}
		}
		if i%3 == 2 {
			if e = s.SetCapabilityGrant(engine.Admin, p.Name, v.ID, "local", true); e != nil {
				t.Fatal(e)
			}
		}
	}
	rows, e := s.MCPServerCatalog(p, "")
	if e != nil || len(rows) != 4 {
		t.Fatalf("projection %v %v", rows, e)
	}
	admin, e := s.MCPServers(engine.Admin)
	if e != nil {
		t.Fatal(e)
	}
	allowed := map[string]bool{}
	for _, v := range admin {
		if _, e = mcpServerAccess(s, p, v.ID); e == nil {
			allowed[v.ID] = true
		}
	}
	for _, v := range rows {
		if !allowed[v.ID] {
			t.Fatal("discovery exceeded live access", v.ID)
		}
		delete(allowed, v.ID)
	}
	if len(allowed) != 0 {
		t.Fatal("discovery lost authorized services", allowed)
	}
	encoded, _ := json.Marshal(rows)
	if strings.Contains(string(encoded), "PRIVATE_SENTINEL") {
		t.Fatal("configuration leaked")
	}
	if e = s.SetCapabilityBinding(engine.Admin, rows[0].ID, "local", false); e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityGrant(engine.Admin, p.Name, rows[1].ID, "local", false); e != nil {
		t.Fatal(e)
	}
	rows, e = s.MCPServerCatalog(p, "")
	if e != nil || len(rows) != 2 {
		t.Fatalf("stale authorization %v %v", rows, e)
	}
	rows, e = s.MCPServerCatalog(p, "missing-node")
	if e != nil || len(rows) != 0 {
		t.Fatalf("node scope %v %v", rows, e)
	}
}

func TestCatalogCursorDetectsSchemaAndMetadataChange(t *testing.T) {
	r := catalogRequest{Query: "fixture", Limit: 1}
	ranked := []catalogItem{{Kind: "tool", ID: "tool:a:one", Title: "one", Schema: json.RawMessage(`{"type":"object"}`)}, {Kind: "tool", ID: "tool:a:two", Title: "two", Schema: json.RawMessage(`{"type":"object"}`)}}
	counts := map[string]int{"tool": 2}
	first, e := catalogPaginate(r, ranked, counts, "complete", 0)
	if e != nil || first.NextCursor == "" {
		t.Fatalf("first %v %v", first, e)
	}
	r.Cursor = first.NextCursor
	ranked[1].Schema = json.RawMessage(`{"type":"array"}`)
	if _, e = catalogPaginate(r, ranked, counts, "complete", 0); e == nil {
		t.Fatal("changed schema accepted old cursor")
	}
	ranked[1].Schema = json.RawMessage(`{"type":"object"}`)
	ranked[0].Summary = "new description"
	if _, e = catalogPaginate(r, ranked, counts, "complete", 0); e == nil {
		t.Fatal("changed metadata accepted old cursor")
	}
}

func TestCatalogSlowServersDoNotStarveRareTool(t *testing.T) {
	// This fixture owns its store, listeners and child processes.
	t.Parallel()
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for i := 0; i < 2; i++ {
		v, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: fmt.Sprintf("rare-target-slow-%d", i), Command: "/bin/sh", Args: []string{"-c", "exec sleep 30"}})
		if e != nil {
			t.Fatal(e)
		}
		if e = s.SetCapabilityBinding(engine.Admin, v.ID, "local", true); e != nil {
			t.Fatal(e)
		}
	}
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	v, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "other-fixture", Command: bin, Args: []string{"-test.run=^TestCatalogRareFixture$", "--", "rare-fixture", "rare-target"}})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityBinding(engine.Admin, v.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	start := time.Now()
	r, e := catalogDispatch(context.Background(), s, engine.Admin, catalogRequest{Action: "search", Kind: "tool", Query: "rare-target"})
	if e != nil {
		t.Fatal(e)
	}
	page := decodeCatalogPage(t, r)
	if len(page.Items) != 1 || page.Items[0].ID != catalogID("tool", v.ID, "rare-target") || page.Coverage != "partial" || page.Unexpanded != 2 {
		t.Fatal(page)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("cold budget exceeded")
	}
}

func TestCatalogIndexedTopPageAndCursor(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	srv, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: "fixture", Command: "true"})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetCapabilityBinding(engine.Admin, srv.ID, "local", true); e != nil {
		t.Fatal(e)
	}
	live, e := mcpServerAccess(s, engine.Admin, srv.ID)
	if e != nil {
		t.Fatal(e)
	}
	server := catalogItem{ID: catalogID("mcp", srv.ID), Title: srv.Name, Node: "local", Revision: live.Revision}
	var items []catalogItem
	for i := 0; i < 33; i++ {
		items = append(items, catalogToolItem(server, srv.ID, fmt.Sprintf("tool_%03d", i), "fixture common 中文", json.RawMessage(`{"type":"object"}`)))
	}
	s.CapabilityRuntime.RememberCatalog(catalogCacheKey(engine.Admin, server), items, true)
	r := catalogRequest{Action: "search", Kind: "tool", Query: "common", Limit: 5}
	var got []string
	for {
		rep, e := catalogDispatch(context.Background(), s, engine.Admin, r)
		if e != nil {
			t.Fatal(e)
		}
		page := decodeCatalogPage(t, rep)
		for _, item := range page.Items {
			got = append(got, item.ID)
		}
		if page.NextCursor == "" {
			break
		}
		r.Cursor = page.NextCursor
	}
	want := catalogRank(items, "common")
	if len(got) != len(want) {
		t.Fatal(got)
	}
	for i := range got {
		if got[i] != want[i].ID {
			t.Fatal(i, got[i], want[i].ID)
		}
	}
	r.Cursor = ""
	rep, e := catalogDispatch(context.Background(), s, engine.Admin, r)
	if e != nil {
		t.Fatal(e)
	}
	r.Cursor = decodeCatalogPage(t, rep).NextCursor
	items[32].Schema = json.RawMessage(`{"type":"object","properties":{"new":{"type":"string"}}}`)
	s.CapabilityRuntime.RememberCatalog(catalogCacheKey(engine.Admin, server), items, true)
	if _, e = catalogDispatch(context.Background(), s, engine.Admin, r); e == nil {
		t.Fatal("stale cursor after metadata change")
	}
}

func TestCatalogSkillIndexTracksGrantAndRevision(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "work", Root: t.TempDir()}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.NewClient(engine.Admin, "alice", "work"); e != nil {
		t.Fatal(e)
	}
	p := engine.Principal{Name: "alice", Workspace: "work"}
	fixture := func(desc string) engine.SkillImport {
		return engine.SkillImport{Folder: "fixture", Files: map[string][]byte{"SKILL.md": []byte("---\nname: fixture\ndescription: " + desc + "\n---\nbody\n")}}
	}
	id, e := s.ImportSkill(engine.Admin, fixture("olduniquemarker"))
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetSkillEnabled(engine.Admin, id, true); e != nil {
		t.Fatal(e)
	}
	if e = s.SetSkillGrant(engine.Admin, id, p.Name, true); e != nil {
		t.Fatal(e)
	}
	source := engine.SkillSource{Package: "fixture", Path: "fixture", Hash: "first"}
	if _, e = s.SyncSkillSource(engine.Admin, id, fixture("olduniquemarker"), source); e != nil {
		t.Fatal(e)
	}
	search := func(q string) catalogPage {
		rep, e := catalogDispatch(context.Background(), s, p, catalogRequest{Action: "search", Kind: "skill", Query: q})
		if e != nil {
			t.Fatal(e)
		}
		return decodeCatalogPage(t, rep)
	}
	if len(search("olduniquemarker").Items) != 1 || len(search("olduniquemarker").Items) != 1 {
		t.Fatal("warm index missing")
	}
	source.Hash = "second"
	if changed, e := s.SyncSkillSource(engine.Admin, id, fixture("newunrelatedtoken"), source); e != nil || !changed {
		t.Fatal(changed, e)
	}
	if len(search("olduniquemarker").Items) != 0 || len(search("newunrelatedtoken").Items) != 1 {
		t.Fatal("revision not reflected")
	}
	if e = s.SetSkillGrant(engine.Admin, id, p.Name, false); e != nil {
		t.Fatal(e)
	}
	if len(search("newunrelatedtoken").Items) != 0 {
		t.Fatal("revoked skill in index")
	}
	if e = s.SetSkillGrant(engine.Admin, id, p.Name, true); e != nil {
		t.Fatal(e)
	}
	if len(search("newunrelatedtoken").Items) != 1 {
		t.Fatal("grant not reflected")
	}
	if e = s.SetSkillEnabled(engine.Admin, id, false); e != nil {
		t.Fatal(e)
	}
	if len(search("newunrelatedtoken").Items) != 0 {
		t.Fatal("disabled skill in index")
	}
}

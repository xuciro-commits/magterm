package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func decodeCatalogPage(t *testing.T, reply ToolReply) catalogPage {
	t.Helper()
	line, _, _ := strings.Cut(reply.Text, "\n")
	var p catalogPage
	if e := json.Unmarshal([]byte(line), &p); e != nil {
		t.Fatalf("catalog page: %v %s", e, reply.Text)
	}
	if len(reply.Text) > catalogPageBudget {
		t.Fatalf("page exceeds budget: %d", len(reply.Text))
	}
	return p
}

func TestCatalogRankingPagingAndBudget(t *testing.T) {
	items := []catalogItem{
		{Kind: "help", ID: "collab.reply", Title: "Reply to a message", terms: "回复 回信 消息"},
		{Kind: "builtin", ID: "browser", Title: "Browser", terms: "浏览器 网页 表单"},
		{Kind: "skill", ID: "xlsx", Title: "Excel", terms: "读取和修改 Excel 表格"},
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
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	// An inert fixture exits on EOF, but emits no MCP initialize response.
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

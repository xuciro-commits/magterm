package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

func TestSkillsExtension(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	token, e := s.NewClient(engine.Admin, "skill-agent", "test")
	if e != nil {
		t.Fatal(e)
	}
	other, e := s.NewClient(engine.Admin, "other-agent", "test")
	if e != nil {
		t.Fatal(e)
	}
	admin, _ := s.AdminToken()
	h := httptest.NewServer(Server{Store: s, AdminToken: admin}.Handler())
	defer h.Close()
	text := []byte("---\nname: example\ndescription: A test skill\nlicense: MIT\nmetadata:\n  author: tester\n---\nUse the attached file.\n")
	binary := []byte{0, 255, 1, 2}
	id, e := s.ImportSkill(engine.Admin, engine.SkillImport{Folder: "example", Files: map[string][]byte{"SKILL.md": text, "references/data.bin": binary}})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.SetSkillEnabled(engine.Admin, id, true); e != nil {
		t.Fatal(e)
	}
	if e = s.SetSkillGrant(engine.Admin, id, "skill-agent", true); e != nil {
		t.Fatal(e)
	}
	if _, e = s.ImportSkill(engine.Admin, engine.SkillImport{Folder: "example", Files: map[string][]byte{"SKILL.md": text, "../escape": binary}}); e == nil {
		t.Fatal("unsafe path accepted")
	}
	connect := func(tok, ver string) *mcp.ClientSession {
		t.Helper()
		remote := NewRemote(h.URL, tok)
		srv := NewMCP(remote.Dispatch)
		a, b := mcp.NewInMemoryTransports()
		ss, e := srv.Connect(ctx, a, nil)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { ss.Close() })
		c := mcp.NewClient(&mcp.Implementation{Name: "skills-test", Version: "1"}, nil)
		if e = mcp.AddSendingCustomMethod[*SkillParams, *SkillListResult](c, "skills/list"); e != nil {
			t.Fatal(e)
		}
		if e = mcp.AddSendingCustomMethod[*SkillParams, *SkillGetResult](c, "skills/get"); e != nil {
			t.Fatal(e)
		}
		cs, e := c.Connect(ctx, b, &mcp.ClientSessionOptions{ProtocolVersion: ver})
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { cs.Close() })
		return cs
	}
	cs := connect(token, "2026-07-28")
	caps := cs.InitializeResult().Capabilities
	if _, ok := caps.Extensions[SkillsExtensionID]; !ok || caps.Resources == nil {
		t.Fatal("extension not advertised")
	}
	list, e := mcp.CallCustomMethod[*SkillParams, *SkillListResult](ctx, cs, "skills/list", &SkillParams{})
	if e != nil || len(list.Skills) != 1 || list.ResultType != "complete" || list.CacheScope != "private" {
		t.Fatalf("list %+v %v", list, e)
	}
	entry := list.Skills[0]
	if entry.Frontmatter["license"] != "MIT" || len(entry.Resources) != 2 {
		t.Fatalf("manifest %+v", entry)
	}
	get, e := mcp.CallCustomMethod[*SkillParams, *SkillGetResult](ctx, cs, "skills/get", &SkillParams{URI: entry.URI})
	if e != nil || get.Skill.URI != entry.URI {
		t.Fatal(get, e)
	}
	rs, e := cs.ListResources(ctx, nil)
	if e != nil || len(rs.Resources) != 1 || rs.Resources[0].URI != entry.URI {
		t.Fatal(rs, e)
	}
	for _, f := range entry.Resources {
		res, e := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: f.URI})
		if e != nil || len(res.Contents) != 1 {
			t.Fatalf("read %s: %v %+v", f.URI, e, res)
		}
		c := res.Contents[0]
		data := c.Blob
		if c.Text != "" {
			data = []byte(c.Text)
		}
		sum := sha256.Sum256(data)
		if "sha256:"+hex.EncodeToString(sum[:]) != f.Digest || len(data) != f.Size {
			t.Fatal("integrity mismatch")
		}
		if f.URI == entry.URI && !bytes.Equal(data, text) {
			t.Fatal("text bytes changed")
		}
	}
	legacy := connect(token, "2025-06-18")
	res, e := legacy.CallTool(ctx, &mcp.CallToolParams{Name: "nodes", Arguments: map[string]any{"action": "skills/read", "uri": entry.URI}})
	if e != nil || res.IsError || res.Content[0].(*mcp.TextContent).Text != string(text) {
		t.Fatal("legacy fallback", res, e)
	}
	// Default nodes exposes a short discovery summary, not skill descriptions.
	summary, e := legacy.CallTool(ctx, &mcp.CallToolParams{Name: "nodes", Arguments: map[string]any{}})
	if e != nil || summary.IsError {
		t.Fatal(summary, e)
	}
	dir := summary.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(dir, "skills=1") || !strings.Contains(dir, "search") || strings.Contains(dir, entry.URI) || strings.Contains(dir, "Use the attached file.") {
		t.Fatal("unexpected summary", dir)
	}
	if e = s.SetSkillGrant(engine.Admin, "builtin-agent-browser", "skill-agent", true); e != nil {
		t.Fatal(e)
	}
	builtins, e := mcp.CallCustomMethod[*SkillParams, *SkillListResult](ctx, cs, "skills/list", &SkillParams{})
	if e != nil || len(builtins.Skills) != 2 {
		t.Fatal(builtins, e)
	}
	var browser engine.SkillEntry
	for _, item := range builtins.Skills {
		if item.Frontmatter["name"] == "agent-browser" {
			browser = item
		}
	}
	if browser.URI == "" {
		t.Fatal("missing built-in browser skill")
	}
	body, e := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: browser.URI})
	if e != nil || len(body.Contents) != 1 || !strings.Contains(body.Contents[0].Text, "agent-browser skills get core") {
		t.Fatal(body, e)
	}
	if e = s.SetSkillGrant(engine.Admin, "builtin-magterm-setup", "skill-agent", true); e != nil {
		t.Fatal(e)
	}
	withSetup, e := mcp.CallCustomMethod[*SkillParams, *SkillListResult](ctx, cs, "skills/list", &SkillParams{})
	if e != nil || len(withSetup.Skills) != 3 {
		t.Fatalf("expected 3 granted skills including magterm-setup, got %+v %v", withSetup, e)
	}
	var setupEntry engine.SkillEntry
	for _, item := range withSetup.Skills {
		if item.Frontmatter["name"] == "magterm-setup" {
			setupEntry = item
		}
	}
	if setupEntry.URI == "" {
		t.Fatal("missing built-in magterm-setup skill")
	}
	setupBody, e := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: setupEntry.URI})
	if e != nil || len(setupBody.Contents) != 1 || !strings.Contains(setupBody.Contents[0].Text, "reliable_ssh") {
		t.Fatalf("unexpected magterm-setup content: %v %+v", e, setupBody)
	}
	if e = s.SetSkillGrant(engine.Admin, "builtin-magterm-setup", "skill-agent", false); e != nil {
		t.Fatal(e)
	}
	if e = s.SetSkillGrant(engine.Admin, "builtin-agent-browser", "skill-agent", false); e != nil {
		t.Fatal(e)
	}
	denied := connect(other, "2026-07-28")
	x, e := mcp.CallCustomMethod[*SkillParams, *SkillListResult](ctx, denied, "skills/list", &SkillParams{})
	if e != nil || len(x.Skills) != 0 {
		t.Fatal("cross actor list", x, e)
	}
	hidden, e := denied.CallTool(ctx, &mcp.CallToolParams{Name: "nodes", Arguments: map[string]any{}})
	if e != nil || hidden.IsError || strings.Contains(hidden.Content[0].(*mcp.TextContent).Text, entry.URI) || strings.Contains(hidden.Content[0].(*mcp.TextContent).Text, browser.URI) {
		t.Fatal("unassigned skill in summary", hidden, e)
	}
	if _, e = denied.ReadResource(ctx, &mcp.ReadResourceParams{URI: entry.URI}); e == nil {
		t.Fatal("cross actor read")
	}
	if e = s.SetSkillGrant(engine.Admin, id, "skill-agent", false); e != nil {
		t.Fatal(e)
	}
	if _, e = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: entry.URI}); e == nil {
		t.Fatal("revoked grant still readable")
	}
	if _, e = mcp.CallCustomMethod[*SkillParams, *SkillGetResult](ctx, cs, "skills/get", &SkillParams{URI: entry.URI}); e == nil {
		t.Fatal("revoked grant get")
	}
	if e = s.SetSkillGrant(engine.Admin, id, "skill-agent", true); e != nil {
		t.Fatal(e)
	}
	if e = s.SetSkillEnabled(engine.Admin, id, false); e != nil {
		t.Fatal(e)
	}
	if _, e = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: entry.URI}); e == nil {
		t.Fatal("disabled still readable")
	}
	tools, e := legacy.ListTools(ctx, nil)
	if e != nil || len(tools.Tools) != 5 {
		t.Fatal("primitives changed")
	}
	// Verify wire result fields, not just SDK structs.
	b, _ := json.Marshal(list)
	if !bytes.Contains(b, []byte(`"resultType":"complete"`)) {
		t.Fatal(string(b))
	}
}

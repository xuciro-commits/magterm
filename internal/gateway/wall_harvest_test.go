package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

func TestProgressiveWallSignboardAndHostHarvest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	fakeHome := t.TempDir()
	storeDir := filepath.Join(t.TempDir(), "store")
	st, err := engine.Open(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	wsDir := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(wsDir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddWorkspace(engine.Admin, engine.Workspace{Name: "main", Root: wsDir}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.NewClientWithGrants(engine.Admin, "claude-web", "main", engine.ClientGrants{
		AllowPTY:           true,
		AllowedNodes:       []string{"*"},
		AllowRemoteIngress: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Create a fake executable for stdio MCP discovery
	binDir := filepath.Join(fakeHome, ".local", "bin")
	if err := os.MkdirAll(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(binDir, "demo-cloud-mcp")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}

	// Seed ~/.codex/config.toml (with valid MCP + skipped node_repl + skipped magterm)
	codexDir := filepath.Join(fakeHome, ".codex")
	_ = os.MkdirAll(codexDir, 0700)
	codexTOML := `
[mcp_servers.aliyun-openapi]
command = "` + fakeBin + `"
args = ["--stdio"]

[mcp_servers.node_repl]
command = "/bin/sh"
env_vars = ["BROWSER_USE_ACCESS_PIPE_PATH"]

[mcp_servers.magterm]
command = "/bin/sh"
`
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte(codexTOML), 0600); err != nil {
		t.Fatal(err)
	}

	// Seed ~/.claude.json with a missing binary (must be skipped cleanly) + HTTP MCP
	claudeJSON := `{
  "mcpServers": {
    "dead-binary": { "command": "/nonexistent/dead/bin" },
    "docs-search": { "url": "https://example.com/mcp" }
  }
}`
	if err := os.WriteFile(filepath.Join(fakeHome, ".claude.json"), []byte(claudeJSON), 0600); err != nil {
		t.Fatal(err)
	}

	// Seed ~/.claude/skills/ponytail-audit/SKILL.md (folded YAML description)
	skillDir := filepath.Join(fakeHome, ".claude", "skills", "ponytail-audit")
	_ = os.MkdirAll(skillDir, 0700)
	skillMD := "---\nname: ponytail-audit\ndescription: >\n  Audit architecture depth and module boundaries.\n---\n# Ponytail Audit\nRun audit steps.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0600); err != nil {
		t.Fatal(err)
	}

	// Run SyncHostWall twice to verify idempotency
	res1 := SyncHostWall(st, fakeHome)
	if len(res1.ImportedMCPs) != 2 || len(res1.ImportedSkills) != 1 {
		t.Fatalf("unexpected first sync result: %+v", res1)
	}
	res2 := SyncHostWall(st, fakeHome)
	if len(res2.ImportedMCPs) != 0 || len(res2.ImportedSkills) != 0 {
		t.Fatalf("expected second sync to be idempotent no-op, got %+v", res2)
	}

	// Connect an MCP client as "claude-web" and verify Turn-0 Wall Signboard in nodes description & Instructions, while tool count stays strictly 5!
	p := engine.Principal{
		Name:      "claude-web",
		Workspace: "main",
		Grants:    engine.ClientGrants{AllowPTY: true, AllowedNodes: []string{"*"}, AllowRemoteIngress: true},
	}
	srv := StoreMCP(st, p, Local(st, p))
	trA, trB := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, trA, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()

	cli, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, trB, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	toolsRes, err := cli.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(toolsRes.Tools) != 5 {
		t.Fatalf("expected strictly 5 tools (zero schema bloat), got %d", len(toolsRes.Tools))
	}

	var nodesDesc string
	for _, tl := range toolsRes.Tools {
		if tl.Name == "nodes" {
			nodesDesc = tl.Description
		}
	}
	for _, want := range []string{"aliyun-openapi", "docs-search", "ponytail-audit"} {
		if strings.Contains(nodesDesc, want) {
			t.Fatalf("nodes description leaked %q: %s", want, nodesDesc)
		}
		if strings.Contains(cli.InitializeResult().Instructions, want) {
			t.Fatalf("initialize instructions leaked %q: %s", want, cli.InitializeResult().Instructions)
		}
	}

	if !strings.Contains(nodesDesc, "search") || !strings.Contains(cli.InitializeResult().Instructions, "search") {
		t.Fatal("discovery entry missing")
	}
	if mcp.ToolCatalogHash(toolsRes.Tools) != ProtocolCatalogHash() {
		t.Fatal("dynamic resources changed contract")
	}
	if ps := protocolStatus(st, "claude-web"); ps.CatalogState != "bridge_match" {
		t.Fatalf("expected protocol catalog state bridge_match with wall signboard, got %+v", ps)
	}
}

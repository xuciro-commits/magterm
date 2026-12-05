package gateway

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"magterm/internal/engine"
)

// The ordinary Go suite does not depend on Node or a proprietary app.
// Opt in with an absolute path to the original DSH SDK's index.mjs.
func TestDSHStockSDKWire(t *testing.T) {
	sdk := os.Getenv("MAGTERM_DSH_MCP_SDK")
	if sdk == "" {
		t.Skip("set MAGTERM_DSH_MCP_SDK to the installed DSH SDK")
	}
	if !filepath.IsAbs(sdk) {
		t.Fatal("SDK path must be absolute")
	}
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	root := t.TempDir()
	if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "dsh-test", Root: root}); e != nil {
		t.Fatal(e)
	}
	tok, e := s.NewClientWithGrants(engine.Admin, "dsh-wire", "dsh-test", engine.ClientGrants{AllowedNodes: []string{"local"}, AllowRemoteIngress: true})
	if e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(NewScopedMCPHandler(s, ""))
	defer srv.Close()
	script := `
import { pathToFileURL } from "node:url";
const { Client, StreamableHTTPClientTransport } = await import(pathToFileURL(process.env.FIXTURE_SDK).href);
import assert from "node:assert/strict";
const c=new Client({name:"dsh-mcp-client",version:"0.0.1"},{
 capabilities:{},versionNegotiation:{mode:"auto"},
 listChanged:{tools:{autoRefresh:false,debounceMs:0,onChanged:()=>{}}}
});
try {
 await c.connect(new StreamableHTTPClientTransport(new URL(process.env.FIXTURE_URL),{
  requestInit:{headers:{Authorization:"Bearer "+process.env.FIXTURE_TOKEN}}
 }));
 assert.equal(c.getNegotiatedProtocolVersion(),"2026-07-28");
 const list=await c.listTools();
 assert.deepEqual(list.tools.map(x=>x.name).sort(),["exec","io","jobs","nodes","session"]);
 const jobs=await c.callTool({name:"jobs",arguments:{}});
 assert.equal(jobs.isError??false,false);
 assert.equal(jobs.structuredContent,undefined);
 for(let i=0;i<5;i++){
  const r=await c.callTool({name:"jobs",arguments:{}});
  assert.equal(r.isError??false,false);
  assert.ok(!r.content.some(x=>x.type==="text"&&x.text.includes(" worker=")));
 }
 assert.ok(jobs.content.some(x=>x.type==="text"&&x.text.includes("no matching jobs")));
 const nodes=await c.callTool({name:"nodes",arguments:{action:"protocol"}});
 assert.equal(nodes.isError??false,false);
 assert.ok(nodes.structuredContent.protocol);
 const bad=await c.callTool({name:"session",arguments:{action:"invalid"}});
 assert.equal(bad.isError,true);
 console.log("auto negotiation 2026-07-28; exactly 5 tools; text-only, structured, and tool-error results accepted");
} finally { await c.close(); }
`

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "--input-type=module", "-e", script)
	cmd.Env = append(os.Environ(), "FIXTURE_SDK="+sdk, "FIXTURE_URL="+srv.URL+"/mcp", "FIXTURE_TOKEN="+tok)
	out, e := cmd.CombinedOutput()
	if e != nil {
		t.Fatalf("stock DSH SDK: %v\n%s", e, out)
	}
	var count int
	if e = s.DB.QueryRow("SELECT count(*) FROM collab_workers WHERE actor='dsh-wire'").Scan(&count); e != nil || count != 0 {
		t.Fatal("unbound DSH SDK created a conversation", count, e)
	}
	t.Log(string(out))
}

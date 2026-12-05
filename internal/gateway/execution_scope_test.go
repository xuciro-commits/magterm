package gateway

import (
	"context"
	"encoding/json"
	"magterm/internal/engine"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOwnExecutionScopeAndCwdDenial(t *testing.T) {
	st, root := openCollabTestEnv(t)
	p := reliabilityClient(t, st, "scope-fixture")
	w, e := st.Workspace(p, p.Workspace)
	if e != nil {
		t.Fatal(e)
	}
	// Another workspace must never appear in the restricted actor's discovery.
	outside := t.TempDir()
	if _, e = st.AddWorkspace(engine.Admin, engine.Workspace{Name: "other-scope", Root: outside}); e != nil {
		t.Fatal(e)
	}
	d := Local(st, p)
	ctx := engine.WithCollabSession(context.Background(), "stdio_0000000000000123")
	r := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "discover"})
	if !strings.Contains(r.Text, "execution_scope=") || !strings.Contains(r.Text, w.Root) || strings.Contains(r.Text, outside) {
		t.Fatal(r.Text)
	}
	if scope, ok := r.Structured["execution_scope"].(map[string]any); !ok || scope["default_cwd"] != w.Root {
		t.Fatal(r.Structured)
	}
	r = reliabilityCall(t, d, ctx, "exec", map[string]any{"capability": "collab", "operation": "checkin", "arguments": map[string]any{"role": "fixture"}})
	h := extractHeaderToken(r.Text, "handle=")
	if h == "" {
		t.Fatal(r.Text)
	}
	bad := func(cwd string) {
		b, _ := json.Marshal(map[string]any{"command": "printf NEVER", "cwd": cwd, "handle": h})
		_, e := d(ctx, "exec", b)
		if e == nil || engine.ErrorEffect(e) != engine.EffectNone || !strings.Contains(e.Error(), w.Root) || strings.Contains(e.Error(), outside) {
			t.Fatal(e)
		}
	}
	bad(outside)
	link := filepath.Join(w.Root, "escape-fixture")
	if e = os.Symlink(outside, link); e != nil {
		t.Fatal(e)
	}
	bad(link)
	var count int
	if e = st.DB.QueryRow("SELECT count(*) FROM jobs WHERE actor=?", p.Name).Scan(&count); e != nil || count != 0 {
		t.Fatal(count, e)
	}
	r = reliabilityCall(t, d, ctx, "exec", map[string]any{"command": "pwd", "handle": h})
	if !strings.Contains(r.Text, w.Root) {
		t.Fatal(r.Text, root)
	}
	if e = st.EditClientWithGrants(engine.Admin, p.Name, p.Name, p.Workspace, &engine.ClientGrants{AllowedNodes: []string{"other-node"}}); e != nil {
		t.Fatal(e)
	}
	scope, e := ownExecutionScope(ctx, st, p, "local")
	if e != nil || len(scope["allowed_roots"].([]string)) != 0 || scope["default_cwd"] != nil {
		t.Fatal(scope, e)
	}

}

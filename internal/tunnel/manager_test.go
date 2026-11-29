package tunnel

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"quickrun/internal/engine"
	"strings"
	"testing"
)

func TestProfileReferencesPrivateCredentials(t *testing.T) {
	root := t.TempDir()
	n := &native{root: root, base: "http://127.0.0.1:18780", exe: "/Applications/My Tool's/bin/quickrun", bin: "/opt/homebrew/bin/tunnel-client"}
	v := engine.Tunnel{Name: "chatgpt-test", TunnelID: "tunnel_test_0123456789abcdef0123456789abcdef"}
	p := string(n.profileBytes(v))
	for _, want := range []string{"https://api.openai.com", "tunnel_test_0123456789abcdef0123456789abcdef", "file:" + filepath.Join(n.dir(v), "runtime.key"), "127.0.0.1:0", "channel: main", "mcp"} {
		if !strings.Contains(p, want) {
			t.Fatal("missing", want)
		}
	}
	if n.label(v) == (&native{root: t.TempDir()}).label(v) {
		t.Fatal("different installation shares launchd label")
	}
	if e := os.MkdirAll(n.dir(v), 0700); e != nil {
		t.Fatal(e)
	}
	if e := privateWrite(n.profile(v), []byte(p)); e != nil {
		t.Fatal(e)
	}
	st, e := os.Stat(n.profile(v))
	if e != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, e)
	}
}

func TestDiscoveryStatus(t *testing.T) {
	for _, c := range []struct{ body, state string }{
		{"{}", "awaiting"},
		{`{"components":{"dispatcher":{"details":{"failures":4}},"harpoon":{"details":{"target_count":0}}}}`, "discovery_failed"},
		{`{"components":{"mcp":{"details":{"initialize":{"ok":true},"tools_list":{"ok":true}}}}}`, "ready"},
		{`{"components":{"mcp":{"state":"discovered","details":{"initialize":{"ok":false},"tools_list":{"ok":true}}},"dispatcher":{"details":{"completed":8,"failures":2}}}}`, "ready"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(c.body)) }))
		st := discoveryStatus(srv.URL)
		srv.Close()
		if st.State != c.state || !st.Ready {
			t.Fatal(st, c.state)
		}
	}
}

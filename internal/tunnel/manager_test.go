package tunnel

import (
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

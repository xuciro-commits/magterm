package tunnel

import (
	"os"
	"path/filepath"
	"quickrun/internal/engine"
	"testing"
	"time"
)

func TestNativeLaunchdLifecycle(t *testing.T) {
	if os.Getenv("QUICKRUN_TEST_NATIVE") != "1" {
		t.Skip("explicit local LaunchAgent smoke")
	}
	root := t.TempDir()
	script := filepath.Join(root, "fake-tunnel-client")
	// Only the OS supervisor is real here. The fixture never accesses the network.
	body := `#!/bin/sh
if [ "$1" = "health" ]; then
 printf '%s\n' '{"healthz":{"ok":true},"readyz":{"ok":true},"control_plane_poll":{"ok":true},"result":"ok"}'
 exit 0
fi
test "$1" = run && test "$2" = --profile-file || exit 1
test -r "$QUICKRUN_TOKEN_FILE" || exit 1
printf 'http://127.0.0.1:9\n' > "$(dirname "$3")/health.url"
exec /bin/sleep 30
`
	if e := os.WriteFile(script, []byte(body), 0700); e != nil {
		t.Fatal(e)
	}
	n := &native{root: root, base: "http://127.0.0.1:18780", exe: "/bin/true", bin: script}
	v := engine.Tunnel{Name: "smoke", TunnelID: "tunnel_test_0123456789abcdef0123456789abcdef", Enabled: true}
	if e := os.MkdirAll(n.dir(v), 0700); e != nil {
		t.Fatal(e)
	}
	for _, f := range []string{"runtime.key", "mcp.token"} {
		if e := os.WriteFile(filepath.Join(n.dir(v), f), []byte("fixture-only"), 0600); e != nil {
			t.Fatal(e)
		}
	}
	t.Cleanup(func() {
		if e := n.Stop(v); e != nil {
			t.Error(e)
		}
	})
	if e := n.Start(v); e != nil {
		t.Fatal(e)
	}
	var st Status
	for i := 0; i < 30; i++ {
		st = n.Status(v)
		if st.Ready {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !st.Ready {
		t.Fatal("fixture supervisor not ready", st)
	}
	if e := n.Start(v); e != nil {
		t.Fatal(e)
	}
	if e := n.Stop(v); e != nil {
		t.Fatal(e)
	}
	if st = n.Status(v); st.State != "stopped" {
		t.Fatal("not stopped", st)
	}
}

package tunnel

import (
	"magterm/internal/engine"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeLaunchdLifecycle(t *testing.T) {
	if os.Getenv("MAGTERM_TEST_NATIVE") != "1" {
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
test -r "$MAGTERM_TOKEN_FILE" || exit 1
printf 'http://127.0.0.1:9\n' > "$(dirname "$3")/health.url"
exec /bin/sleep 30
`
	if e := os.WriteFile(script, []byte(body), 0700); e != nil {
		t.Fatal(e)
	}
	exe := filepath.Join(root, "fake-magterm")
	if e := os.WriteFile(exe, []byte("revision-1"), 0700); e != nil {
		t.Fatal(e)
	}
	n := &native{root: root, base: "http://127.0.0.1:18780", exe: exe, bin: script}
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
	_, oldPID := n.loaded(v)
	if oldPID == 0 {
		t.Fatal("missing fixture PID")
	}
	if e := n.Start(v); e != nil {
		t.Fatal(e)
	}
	if _, pid := n.loaded(v); pid != oldPID {
		t.Fatal("unchanged runtime restarted", oldPID, pid)
	}
	if e := os.WriteFile(exe, []byte("revision-2"), 0700); e != nil {
		t.Fatal(e)
	}
	if e := n.Start(v); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 30; i++ {
		_, pid := n.loaded(v)
		if pid != 0 && pid != oldPID && n.Status(v).Ready {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, pid := n.loaded(v); pid == 0 || pid == oldPID || !n.Status(v).Ready {
		t.Fatal("updated runtime not reloaded", oldPID, pid)
	}
	if e := n.Stop(v); e != nil {
		t.Fatal(e)
	}
	if st = n.Status(v); st.State != "stopped" {
		t.Fatal("not stopped", st)
	}
}

func TestRuntimeRevision(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "magterm")
	bin := filepath.Join(root, "tunnel-client")
	for _, p := range []string{exe, bin} {
		if err := os.WriteFile(p, []byte("v1"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	n := &native{root: root, base: "http://127.0.0.1:18780", exe: exe, bin: bin}
	v := engine.Tunnel{Name: "fixture", TunnelID: "tunnel_test", Enabled: true}
	if err := os.MkdirAll(n.dir(v), 0700); err != nil {
		t.Fatal(err)
	}
	first, err := n.runtimeRevision(v)
	if err != nil || n.runtimeCurrent(v, first) {
		t.Fatal("missing revision must not be current", err)
	}
	if err := privateWrite(n.profile(v), n.profileBytes(v)); err != nil {
		t.Fatal(err)
	}
	if err := privateWrite(n.revisionFile(v), []byte(first+"\n")); err != nil {
		t.Fatal(err)
	}
	if !n.runtimeCurrent(v, first) {
		t.Fatal("unchanged revision must be current")
	}
	if err := os.WriteFile(exe, []byte("v2"), 0700); err != nil {
		t.Fatal(err)
	}
	second, err := n.runtimeRevision(v)
	if err != nil || first == second || n.runtimeCurrent(v, second) {
		t.Fatal("same-path binary replacement not detected", err)
	}
	n.base = "http://127.0.0.1:18782"
	third, err := n.runtimeRevision(v)
	if err != nil || second == third {
		t.Fatal("configuration change not detected", err)
	}
}

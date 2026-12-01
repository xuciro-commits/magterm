package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

func TestTemporaryAssistanceCLI(t *testing.T) {
	bin := os.Getenv("MAGTERM_TEST_BINARY")
	if bin == "" {
		t.Skip("set MAGTERM_TEST_BINARY to real CLI")
	}
	bin, e := filepath.Abs(bin)
	if e != nil {
		t.Fatal(e)
	}
	for _, mode := range []string{"once-direct", "timed-relay", "expired-direct", "python-host", "node-host", "shell-host"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
			defer cancel()
			store, e := engine.Open(t.TempDir())
			if e != nil {
				t.Fatal(e)
			}
			defer store.Close()
			admin, e := store.AdminToken()
			if e != nil {
				t.Fatal(e)
			}
			app := httptest.NewServer(Server{Store: store, AdminToken: admin}.Handler())
			defer app.Close()
			ingress := httptest.NewServer(NewScopedMCPHandler(store, app.URL))
			defer ingress.Close()
			life := engine.AssistancePolicy{Lifetime: "once"}
			if mode != "once-direct" {
				life = engine.AssistancePolicy{Lifetime: "timed", DurationSec: 60}
			}
			var inv engine.DeviceInvite
			var hub string
			if mode == "timed-relay" {
				r := httptest.NewServer(relay.NewHub().HTTPHandler(engine.Version))
				defer r.Close()
				inv, hub, e = (Server{Store: store}).makeRelayInvitePolicy(ctx, engine.Admin, "assist", "assist", "terminal", r.URL, life)
			} else {
				inv, e = store.CreateDeviceInvitePolicy(engine.Admin, "assist", "assist", "terminal", life)
				hub = ingress.URL
			}
			if e != nil {
				t.Fatal(e)
			}
			c, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan struct{})
			go func() { defer close(done); RunRelayEnrollment(c, store) }()
			beat := make(chan struct{})
			go func() { defer close(beat); RunAssistanceHeartbeat(c, store) }()
			defer func() { stop(); <-done; <-beat }()
			tok := EncodeInvitation(hub, inv)
			root := t.TempDir()
			env := append(os.Environ(), "TMPDIR="+root, "MAGTERM_HOME="+filepath.Join(root, "normal-state"))
			bad := exec.CommandContext(ctx, bin, "join", "--invite-stdin", "--background")
			bad.Stdin = strings.NewReader(tok)
			bad.Env = env
			if e = bad.Run(); e == nil {
				t.Fatal("temporary background allowed")
			}
			cmd := exec.CommandContext(ctx, bin, "join", "--invite-stdin")
			cmd.Env = env
			cmd.Dir = root
			cmd.Stdin = strings.NewReader(tok)
			if strings.HasSuffix(mode, "-host") {
				runtime := strings.TrimSuffix(mode, "-host")
				program := map[string]string{"python": "python3", "node": "node", "shell": "sh"}[runtime]
				path, e := exec.LookPath(program)
				if e != nil {
					t.Skip("host runtime unavailable")
				}
				payload, e := PrepareBootstrap(ctx, root, BootstrapPrepareRequest{Invitation: tok, Runtime: runtime, Capabilities: BootstrapCapabilities{NativeReady: true}, Policy: BootstrapPolicy{Native: true}})
				if e != nil || payload.Method != "native_existing" || payload.Source == "" {
					t.Fatal("host preparation", e)
				}
				cmd = exec.CommandContext(ctx, path, "-")
				if e = os.Symlink(bin, filepath.Join(root, "magterm")); e != nil {
					t.Fatal(e)
				}
				cmd.Env = append(env, "PATH="+root+":"+os.Getenv("PATH"))
				cmd.Dir = root
				cmd.Stdin = strings.NewReader(payload.Source)
			}
			var log bytes.Buffer
			cmd.Stdout = &log
			cmd.Stderr = &log
			if e = cmd.Start(); e != nil {
				t.Fatal(e)
			}
			wait := make(chan error, 1)
			go func() { wait <- cmd.Wait() }()
			waited := false
			defer func() {
				if !waited {
					_ = cmd.Process.Kill()
					<-wait
				}
			}()
			online := false
			for i := 0; i < 80; i++ {
				if n, e := store.Node(inv.Name); e == nil && store.ProbeOneNode(ctx, n).Online {
					online = true
					break
				}
				select {
				case e := <-wait:
					waited = true
					t.Fatal("assist exited early", e, log.String())
				default:
				}
				time.Sleep(200 * time.Millisecond)
			}
			if !online {
				t.Fatal("not online")
			}
			d := LocalWithBase(store, engine.Admin, app.URL)
			v, e := d(ctx, "exec", json.RawMessage(`{"node":"assist","argv":["printf","ASSIST_OK"]}`))
			if e != nil || !strings.Contains(v.Text, "ASSIST_OK") {
				t.Fatal("actual execution", e, v.Text)
			}
			// Start an owned job and confirm it is really alive before stop.
			marker := filepath.Join(root, "assist-job.pid")
			raw, _ := json.Marshal(map[string]any{"node": "assist", "command": "echo $$ > " + shellWord(marker) + "; exec sleep 60", "background": true})
			if _, e = d(ctx, "exec", raw); e != nil {
				t.Fatal("start active job", e)
			}
			pid := 0
			for i := 0; i < 50; i++ {
				if b, e := os.ReadFile(marker); e == nil {
					pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
					if pid > 0 {
						break
					}
				}
				time.Sleep(100 * time.Millisecond)
			}
			if pid <= 0 || syscall.Kill(pid, 0) != nil {
				t.Fatal("active job not running")
			}
			if mode == "once-direct" {
				if e = cmd.Process.Signal(os.Interrupt); e != nil {
					t.Fatal(e)
				}
			} else if mode == "timed-relay" || strings.HasSuffix(mode, "-host") {
				req, _ := http.NewRequestWithContext(ctx, "DELETE", app.URL+"/api/v1/nodes/assist", nil)
				req.Header.Set("Authorization", "Bearer "+admin)
				resp, e := http.DefaultClient.Do(req)
				if e != nil {
					t.Fatal(e)
				}
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Fatal(resp.StatusCode)
				}
			} else {
				if _, e = store.DB.Exec("UPDATE callback_peers SET assist_until=? WHERE name=?", time.Now().Add(-time.Second).UnixMilli(), inv.Name); e != nil {
					t.Fatal(e)
				}
				if e = store.Sweep(); e != nil {
					t.Fatal(e)
				}
			}
			select {
			case e = <-wait:
				waited = true
				if e != nil {
					t.Fatal("assist exit", e, log.String())
				}
			case <-time.After(25 * time.Second):
				t.Fatal("assist did not stop")
			}
			if syscall.Kill(pid, 0) == nil {
				t.Fatal("owned job still alive after assistance exit")
			}
			if _, e = store.Node(inv.Name); !errors.Is(e, engine.ErrNotFound) {
				t.Fatal("node not revoked", e)
			}
			files, e := os.ReadDir(root)
			if e != nil {
				t.Fatal(e)
			}
			for _, f := range files {
				if strings.HasPrefix(f.Name(), "magterm-assist-") || f.Name() == "normal-state" {
					t.Fatal("persistent residue", f.Name())
				}
			}
			if _, e = d(ctx, "exec", json.RawMessage(`{"node":"assist","argv":["printf","REVOKED"]}`)); e == nil {
				t.Fatal("execution allowed after stop")
			}
		})
	}
}

func TestTemporaryBootstrapNoInstall(t *testing.T) {
	inv := engine.DeviceInvite{Name: "test", Role: "terminal", Code: strings.Repeat("a", 48), Expires: time.Now().Add(time.Minute).UnixMilli(), AssistancePolicy: engine.AssistancePolicy{Lifetime: "once"}}
	script := deviceBootstrap("https://example.test", inv)
	if strings.Contains(script, "install -m 700") || strings.Contains(script, "join --background") || !strings.Contains(script, "join --invite-stdin") {
		t.Fatal("temporary bootstrap may persist")
	}
}

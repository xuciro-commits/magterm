package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/testfixture"
)

// The same machine-readable cases execute the actual tool dispatch against
// local Go and the real Python/Node join scripts, with a filesystem witness.
func assertTaskContract(t *testing.T, ctx context.Context, s *engine.Store, node, workspace string) {
	t.Helper()
	raw, e := os.ReadFile("testdata/task_contract.json")
	if e != nil {
		t.Fatal(e)
	}
	var fixture struct {
		Version int
		Cases   []struct {
			Name, Tool, Expect string
			Args               map[string]any
		}
		Marker string
	}
	if e = json.Unmarshal(raw, &fixture); e != nil || fixture.Version != 1 {
		t.Fatalf("contract: %v", e)
	}
	marker := filepath.Join(t.TempDir(), "effect")
	var first string
	for _, tc := range fixture.Cases {
		args := tc.Args
		if cmd, ok := args["command"].(string); ok {
			args["command"] = strings.ReplaceAll(cmd, "{{marker}}", strconvQuote(marker))
		}
		args["node"] = node
		args["workspace"] = workspace
		b, _ := json.Marshal(args)
		rep, err := Local(s, engine.Admin)(ctx, tc.Tool, b)
		effect := rep.Effect
		if err != nil {
			effect = engine.ErrorEffect(err)
		}
		if tc.Expect == "none" {
			if (err == nil && !rep.IsError) || effect != engine.EffectNone {
				t.Fatalf("%s: want rejection before dispatch; effect=%q reply=%+v err=%v", tc.Name, effect, rep, err)
			}
			continue
		}
		if err != nil || rep.IsError {
			t.Fatalf("%s: %+v %v", tc.Name, rep, err)
		}
		id := extractMutualJobID(rep.Text)
		if id == "" {
			t.Fatalf("%s: missing handle: %s", tc.Name, rep.Text)
		}
		if first == "" {
			first = id
		} else if tc.Expect == "same" && id != first {
			t.Fatal("replay created another task")
		} else if tc.Expect == "new" && id == first {
			t.Fatal("new intent reused old task")
		}
	}
	if b, e := os.ReadFile(marker); e != nil || string(b) != fixture.Marker {
		t.Fatalf("real side effects=%q err=%v", b, e)
	}
	t.Logf("%s: %d shared launch contract cases, exact side effects %q", node, len(fixture.Cases), fixture.Marker)
}

func TestSharedTaskContract(t *testing.T) {
	t.Run("go-local", func(t *testing.T) {
		s, e := engine.Open(t.TempDir())
		if e != nil {
			t.Fatal(e)
		}
		defer s.Close()
		if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "remote", Root: t.TempDir()}); e != nil {
			t.Fatal(e)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assertTaskContract(t, ctx, s, "local", "remote")
	})
	t.Run("native-ssh", func(t *testing.T) {
		port, key, cfg, root := testfixture.StartEphemeralSSHD(t)
		s, e := engine.Open(t.TempDir())
		if e != nil {
			t.Fatal(e)
		}
		defer s.Close()
		_, e = s.AddNode(engine.Admin, engine.NodeCreate{Name: "ssh-contract", Mode: "ssh", SSHTarget: "testbox", SSHPort: port, SSHIdentity: key, SSHConfig: cfg, DefaultCwd: root})
		if e != nil {
			t.Fatal(e)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		assertTaskContract(t, ctx, s, "ssh-contract", "remote")
	})
	for _, kind := range []string{"python_cmd", "node_cmd"} {
		t.Run(kind, func(t *testing.T) {
			s, node, cleanup := startMutualPolyAgent(t, kind)
			defer cleanup()
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			assertTaskContract(t, ctx, s, node, "remote")
		})
	}
}

func TestHumanExplicitRequestBindingAndTTL(t *testing.T) {
	dir := t.TempDir()
	s, e := engine.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	spec := engine.HumanAskSpec{Node: "local", Kind: "ask", Prompt: "fixture", AllowInput: true, TTLS: 60, RequestID: "first"}
	first, _, _, e := s.StartHumanAsk(engine.Admin, spec)
	if e != nil {
		t.Fatal(e)
	}
	spec.RequestID = "second"
	second, _, reused, e := s.StartHumanAsk(engine.Admin, spec)
	if e != nil || reused || second.ID == first.ID {
		t.Fatalf("explicit key not bound: %v %v", reused, e)
	}
	if _, won, e := ResolveHumanAsk(s, second.ID, true, "fixture answer", "console"); e != nil || !won {
		t.Fatal(e)
	}
	s.Close()
	s, e = engine.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	again, _, reused, e := s.StartHumanAsk(engine.Admin, spec)
	if e != nil || !reused || again.ID != second.ID || again.State != "succeeded" {
		t.Fatalf("reopened key did not bind: %+v %v", again, e)
	}
	spec.TTLS = 120
	if _, _, _, e = s.StartHumanAsk(engine.Admin, spec); engine.ErrorEffect(e) != engine.EffectNone {
		t.Fatalf("TTL collision not rejected: %v", e)
	}
	spec.RequestID = ""
	spec.TTLS = 60
	anon, _, reused, e := s.StartHumanAsk(engine.Admin, spec)
	if e != nil || !reused || anon.ID != first.ID {
		t.Fatalf("anonymous question dedup lost: %+v %v", anon, e)
	}
}

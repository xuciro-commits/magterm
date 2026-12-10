package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestCollabNewPeerArrivalSingleShotAndWorkspaceIsolation(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ws1Root := t.TempDir()
	ws2Root := t.TempDir()
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws1", Root: ws1Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws2", Root: ws2Root}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "lead", "ws1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "peer1", "ws1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClient(engine.Admin, "otherws", "ws2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.NewClientWithGrants(engine.Admin, "isolated", "ws1", engine.ClientGrants{AllowedNodes: []string{"local"}, DisallowCollab: true}); err != nil {
		t.Fatal(err)
	}

	pLead := engine.Principal{Name: "lead", Workspace: "ws1"}
	pPeer1 := engine.Principal{Name: "peer1", Workspace: "ws1"}
	pOtherWS := engine.Principal{Name: "otherws", Workspace: "ws2"}
	pIsolated := engine.Principal{Name: "isolated", Workspace: "ws1", Grants: engine.ClientGrants{DisallowCollab: true}}

	ctx := engine.WithCollabStatelessHTTP(context.Background())
	dLead := Local(s, pLead)

	// 0. A pre-existing worker in ws1 before lead checks in must NOT trigger a new-arrival hint on lead's subsequent calls.
	if _, err := s.CheckinWorker(pPeer1, "", nil, engine.CollabCheckinSpec{StatelessHTTP: true, Role: "pre-existing", Cwd: ws1Root, ExplicitCwd: true}); err != nil {
		t.Fatal(err)
	}

	project := filepath.Join(ws1Root, "magterm")
	sibling := filepath.Join(ws1Root, "magterm-notes")
	for _, dir := range []string{filepath.Join(project, "docs"), sibling} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	wLead, err := s.CheckinWorker(pLead, "", nil, engine.CollabCheckinSpec{StatelessHTTP: true, Role: "lead-architect", Cwd: project, ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}

	callJobs := func() string {
		t.Helper()
		raw, _ := json.Marshal(ExecArgs{Handle: wLead.SelfHandle(), Cwd: project, Command: "true"})
		rep, cErr := dLead(ctx, "exec", raw)
		if cErr != nil {
			t.Fatalf("exec call failed: %v", cErr)
		}
		return rep.Text
	}

	if out0 := callJobs(); strings.Contains(out0, "peer_joined=") {
		t.Fatalf("unexpected peer_joined for pre-existing worker:\n%s", out0)
	}

	// 1. Peer in ws2 and DisallowCollab peer in ws1 arrive -> zero leak to lead in ws1!
	if _, err := s.CheckinWorker(pOtherWS, "", nil, engine.CollabCheckinSpec{StatelessHTTP: true, Role: "ws2-secret", Cwd: ws2Root, ExplicitCwd: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CheckinWorker(pIsolated, "", nil, engine.CollabCheckinSpec{StatelessHTTP: true, Role: "no-collab", Cwd: ws1Root, ExplicitCwd: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CheckinWorker(pPeer1, "", nil, engine.CollabCheckinSpec{StatelessHTTP: true, Role: "other-project", Cwd: sibling, ExplicitCwd: true}); err != nil {
		t.Fatal(err)
	}
	if out1 := callJobs(); strings.Contains(out1, "peer_joined=") {
		t.Fatalf("unrelated peer leaked into peer_joined:\n%s", out1)
	}

	// A peer in a child directory of our project gets one arrival hint.
	wNewPeer, err := s.CheckinWorker(pPeer1, "", nil, engine.CollabCheckinSpec{StatelessHTTP: true, Role: "只读研究恢复链路", Cwd: filepath.Join(project, "docs"), ExplicitCwd: true})
	if err != nil {
		t.Fatal(err)
	}
	out2 := callJobs()
	if !strings.Contains(out2, "peer_joined="+wNewPeer.ID) {
		t.Fatalf("expected one-shot peer_joined=%s on next call, got:\n%s", wNewPeer.ID, out2)
	}
	if out3 := callJobs(); strings.Contains(out3, "peer_joined=") {
		t.Fatalf("expected zero repeat peer_joined on subsequent call, got:\n%s", out3)
	}
}

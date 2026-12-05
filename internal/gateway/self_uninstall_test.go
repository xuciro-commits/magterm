package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

func TestDeleteNodeTriggersRemoteSelfUninstallAndProtectsIndependentController(t *testing.T) {
	hub := relay.NewHub()
	relaySrv := httptest.NewServer(hub.HTTPHandler("test"))
	defer relaySrv.Close()

	ctrlStore, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlStore.Close()
	adminTok, err := ctrlStore.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrlStore.SetRelayAddress(relaySrv.URL); err != nil {
		t.Fatal(err)
	}
	ctrlSrv := httptest.NewServer(Server{Store: ctrlStore, AdminToken: adminTok}.Handler())
	defer ctrlSrv.Close()
	ctrlGW := Server{Store: ctrlStore, AdminToken: adminTok}

	minted1, err := ctrlGW.MintRelayJoin(engine.Admin, "win-terminal", "深圳 Windows 本", "", "")
	if err != nil {
		t.Fatal(err)
	}
	bundle1, _ := minted1["bundle"].(string)
	epDir1 := t.TempDir()
	if _, err := SaveJoinedBundle(epDir1, bundle1); err != nil {
		t.Fatal(err)
	}
	epStore1, err := engine.Open(epDir1)
	if err != nil {
		t.Fatal(err)
	}
	defer epStore1.Close()

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	agentExited1 := make(chan struct{})
	go func() {
		defer close(agentExited1)
		RunJoinedRelayAgentWithMode(ctx1, epStore1, true)
	}()

	n1, _ := ctrlStore.Node("win-terminal")
	deadline := time.Now().Add(5 * time.Second)
	for {
		pctx, pcancel := context.WithTimeout(ctx1, time.Second)
		v := ctrlStore.ProbeOneNode(pctx, n1)
		pcancel()
		if v.Online {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("win-terminal did not come online: %+v", v)
		}
		time.Sleep(50 * time.Millisecond)
	}

	reqDel1, _ := http.NewRequest(http.MethodDelete, ctrlSrv.URL+"/api/v1/nodes/win-terminal", nil)
	reqDel1.Header.Set("Authorization", "Bearer "+adminTok)
	resp1, err := http.DefaultClient.Do(reqDel1)
	if err != nil {
		t.Fatal(err)
	}
	var delBody1 map[string]any
	_ = json.NewDecoder(resp1.Body).Decode(&delBody1)
	resp1.Body.Close()
	if resp1.StatusCode != 200 || delBody1["remote_uninstall"] != "started" {
		t.Fatalf("expected remote_uninstall=started for pure terminal, got status=%d body=%+v", resp1.StatusCode, delBody1)
	}
	if _, err := os.Stat(joinedStatePath(epDir1)); !os.IsNotExist(err) {
		t.Fatalf("expected joined_relay.json removed on pure terminal, err=%v", err)
	}

	minted2, err := ctrlGW.MintRelayJoinWithRole(engine.Admin, "peer-server", "多头服务器", "gateway", "", "")
	if err != nil {
		t.Fatal(err)
	}
	bundle2, _ := minted2["bundle"].(string)
	epDir2 := t.TempDir()
	if _, err := SaveJoinedBundle(epDir2, bundle2); err != nil {
		t.Fatal(err)
	}
	epStore2, err := engine.Open(epDir2)
	if err != nil {
		t.Fatal(err)
	}
	defer epStore2.Close()
	ownRoot := t.TempDir()
	if _, err := epStore2.AddWorkspace(engine.Admin, engine.Workspace{Name: "projects", Root: ownRoot}); err != nil {
		t.Fatal(err)
	}
	if IsPureControlledEndpoint(epStore2) {
		t.Fatal("expected IsPureControlledEndpoint=false when local workspace 'projects' exists")
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go RunJoinedRelayAgent(ctx2, epStore2)

	n2, _ := ctrlStore.Node("peer-server")
	deadline = time.Now().Add(5 * time.Second)
	for {
		pctx, pcancel := context.WithTimeout(ctx2, time.Second)
		v := ctrlStore.ProbeOneNode(pctx, n2)
		pcancel()
		if v.Online {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("peer-server did not come online: %+v", v)
		}
		time.Sleep(50 * time.Millisecond)
	}

	reqDel2, _ := http.NewRequest(http.MethodDelete, ctrlSrv.URL+"/api/v1/nodes/peer-server", nil)
	reqDel2.Header.Set("Authorization", "Bearer "+adminTok)
	resp2, err := http.DefaultClient.Do(reqDel2)
	if err != nil {
		t.Fatal(err)
	}
	var delBody2 map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&delBody2)
	resp2.Body.Close()
	if resp2.StatusCode != 200 || delBody2["remote_uninstall"] != "unbind_only" {
		t.Fatalf("expected remote_uninstall=unbind_only for independent server, got status=%d body=%+v", resp2.StatusCode, delBody2)
	}
	wss2, _ := epStore2.Workspaces(engine.Admin)
	foundProjects := false
	for _, w := range wss2 {
		if w.Name == "projects" {
			foundProjects = true
		}
	}
	if !foundProjects {
		t.Fatal("independent server workspace 'projects' must remain intact")
	}

	minted3, err := ctrlGW.MintRelayJoin(engine.Admin, "sleeping-laptop", "合盖笔记本", "", "")
	if err != nil {
		t.Fatal(err)
	}
	bundle3, _ := minted3["bundle"].(string)
	epDir3 := t.TempDir()
	if _, err := SaveJoinedBundle(epDir3, bundle3); err != nil {
		t.Fatal(err)
	}
	reqDel3, _ := http.NewRequest(http.MethodDelete, ctrlSrv.URL+"/api/v1/nodes/sleeping-laptop", nil)
	reqDel3.Header.Set("Authorization", "Bearer "+adminTok)
	resp3, err := http.DefaultClient.Do(reqDel3)
	if err != nil {
		t.Fatal(err)
	}
	var delBody3 map[string]any
	_ = json.NewDecoder(resp3.Body).Decode(&delBody3)
	resp3.Body.Close()
	if resp3.StatusCode != 200 || delBody3["remote_uninstall"] != "queued_on_relay" {
		t.Fatalf("expected remote_uninstall=queued_on_relay for sleeping laptop, got status=%d body=%+v", resp3.StatusCode, delBody3)
	}

	epStore3, err := engine.Open(epDir3)
	if err != nil {
		t.Fatal(err)
	}
	defer epStore3.Close()
	ctx3, cancel3 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel3()
	wakeDone := make(chan struct{})
	go func() {
		defer close(wakeDone)
		RunJoinedRelayAgentWithMode(ctx3, epStore3, true)
	}()
	select {
	case <-wakeDone:
	case <-time.After(4 * time.Second):
		t.Fatal("woken revoked agent did not self-terminate on relay revoke")
	}
	if _, err := os.Stat(joinedStatePath(epDir3)); !os.IsNotExist(err) {
		t.Fatalf("expected joined_relay.json cleaned upon wake-up revoke, err=%v", err)
	}
}

// A separate fixture PID must never match the installed service. Nested PID
// fields or a partial string match cannot grant ownership.
func TestSelfUninstallServiceOwnership(t *testing.T) {
	for _, tc := range []struct {
		out  string
		pid  int
		want bool
	}{
		{"gui/501/dev.magterm = {\n\tpid = 88113\n}", 88113, true},
		{"gui/501/dev.magterm = {\n\tpid = 88113\n}", 881, false},
		{"gui/501/dev.magterm = {\n\tpid = 88113\n}", 88406, false},
		{"gui/501/dev.magterm = {\n\tchild = {\n\t\tpid = 88406\n\t}\n}", 88406, false},
		{"\tpid = 0", 0, false},
	} {
		if got := launchdOwnsPID(tc.out, tc.pid); got != tc.want {
			t.Fatalf("launchd ownership pid=%d: %t", tc.pid, got)
		}
	}
	if !systemdOwnsPID("88113\n", 88113) || systemdOwnsPID("88113\n", 88406) || systemdOwnsPID("0", 0) || systemdOwnsPID("not running", 88113) {
		t.Fatal("systemd ownership mismatch")
	}
}

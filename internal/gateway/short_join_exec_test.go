package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

func TestShortJoinExecCodeCompactScriptAndMultiTenantSlot(t *testing.T) {
	hub := relay.NewHub()
	relaySrv := httptest.NewServer(hub.HTTPHandler("1.2.10"))
	defer relaySrv.Close()

	// Spin up a second independent controller ingress on the same relay so slot routing
	// cannot fall back to single-ingress shortcut and must use X-Magterm-Join-Slot!
	dirOther := t.TempDir()
	storeOther, err := engine.Open(dirOther)
	if err != nil {
		t.Fatal(err)
	}
	defer storeOther.Close()
	_ = storeOther.SetRelayAddress(relaySrv.URL)
	_ = SetMobileRemoteEnabled(dirOther, true)
	ctxOther, cancelOther := context.WithCancel(context.Background())
	defer cancelOther()
	mgrOther := NewMCPIngressManager(storeOther, "", 0, nil)
	mgrOther.Start(ctxOther)
	defer mgrOther.Close()

	dir := t.TempDir()
	store, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_ = store.SetRelayAddress(relaySrv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr := NewMCPIngressManager(store, "", 0, nil)
	mgr.Start(ctx)
	defer mgr.Close()

	srv := Server{Store: store, MCPIngress: mgr}
	minted, err := srv.MintRelayJoinWithRole(engine.Admin, "sz-book", "深圳笔记本", "terminal", "", "")
	if err != nil {
		t.Fatal(err)
	}
	shortCode, _ := minted["short_code"].(string)

	waitForCondition(t, 4*time.Second, func() bool {
		return hub.OnlineMCPIngresses() == 2
	})
	time.Sleep(80 * time.Millisecond)

	claimPayload, _ := json.Marshal(map[string]string{"code": shortCode})
	cResp, err := http.Post(relaySrv.URL+"/j/claim", "application/json", bytes.NewReader(claimPayload))
	if err != nil {
		t.Fatal(err)
	}
	if gotHdr := cResp.Header.Get("X-Magterm-Join-Slot"); gotHdr != "" {
		t.Fatalf("expected internal slot header stripped, got %q", gotHdr)
	}
	var claimed map[string]any
	_ = json.NewDecoder(cResp.Body).Decode(&claimed)
	cResp.Body.Close()
	execCode, _ := claimed["exec_token"].(string)
	if cResp.StatusCode != http.StatusOK || len(execCode) != 8 {
		t.Fatalf("expected 8-char exec code, got status=%d val=%q", cResp.StatusCode, execCode)
	}

	// Immediately fetch /j/{code}?os=windows without sleeping: synchronous slot registration must route cleanly!
	r1, err := http.Get(relaySrv.URL + "/j/" + execCode + "?os=windows")
	if err != nil {
		t.Fatal(err)
	}
	body1, _ := io.ReadAll(r1.Body)
	r1.Body.Close()
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on exec code, got %d: %s", r1.StatusCode, string(body1))
	}
	if len(body1) >= 8192 || strings.Contains(string(body1), "zlib") {
		t.Fatalf("expected compact native script (<8KB, no embedded polyglot), got len=%d", len(body1))
	}

	// Second fetch of the same exec code must return 410 Gone (burned on first execution)
	r2, err := http.Get(relaySrv.URL + "/j/" + execCode + "?os=windows")
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusGone {
		t.Fatalf("expected 410 Gone on 2nd fetch of exec code, got %d", r2.StatusCode)
	}
}

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

func TestMobileRemoteRelayEndToEndAndBoundaries(t *testing.T) {
	hub := relay.NewHub()
	relaySrv := httptest.NewServer(hub.HTTPHandler("1.2.3-test"))
	defer relaySrv.Close()

	dir := t.TempDir()
	store, err := engine.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	if err := store.SetRelayAddress(relaySrv.URL); err != nil {
		t.Fatalf("set relay address: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	emb := NewEmbeddedRelay(dir)
	defer emb.Close()
	mgr := NewMCPIngressManager(store, "http://127.0.0.1:18780", 18781, emb)
	mgr.Start(ctx)
	defer mgr.Close()

	adminTok, _ := store.AdminToken()
	gwSrv := Server{
		Store:         store,
		AdminToken:    adminTok,
		BaseURL:       "http://127.0.0.1:18780",
		EmbeddedRelay: emb,
		MCPIngress:    mgr,
	}
	adminHTTP := httptest.NewServer(gwSrv.Handler())
	defer adminHTTP.Close()
	var adminStatus map[string]any
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest("GET", adminHTTP.URL+"/api/v1/mobile-remote", nil)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&adminStatus)
			_ = resp.Body.Close()
			if ok, _ := adminStatus["online"].(bool); ok {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	if ok, _ := adminStatus["online"].(bool); !ok {
		t.Fatalf("expected outbound mobile relay tunnel online with 0 MCP clients, got: %+v", adminStatus)
	}

	pairURL, _ := adminStatus["pair_url"].(string)
	baseURL, _ := adminStatus["base_url"].(string)
	pinCode, _ := adminStatus["pin_code"].(string)
	qrSVG, _ := adminStatus["qr_svg"].(string)
	if !strings.HasPrefix(pairURL, relaySrv.URL+"/m/in_") || !strings.Contains(pairURL, "?p=mp_") {
		t.Fatalf("unexpected pair_url: %q", pairURL)
	}
	if len(pinCode) != 6 || !strings.Contains(qrSVG, "<svg") {
		t.Fatalf("expected 6-digit pin and SVG QR, got pin=%q svgLen=%d", pinCode, len(qrSVG))
	}

	u, err := url.Parse(pairURL)
	if err != nil {
		t.Fatalf("parse pair_url: %v", err)
	}
	pairSecret := u.Query().Get("p")

	noRedirectClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	noSlashURL := strings.TrimSuffix(baseURL, "/") + "?p=" + pairSecret
	redirResp, err := noRedirectClient.Get(noSlashURL)
	if err != nil {
		t.Fatalf("GET no-slash URL: %v", err)
	}
	_ = redirResp.Body.Close()
	if redirResp.StatusCode != http.StatusFound || !strings.HasSuffix(redirResp.Header.Get("Location"), "/?p="+pairSecret) {
		t.Fatalf("expected 302 preserving query, got %d Location=%q", redirResp.StatusCode, redirResp.Header.Get("Location"))
	}

	for _, subPath := range []string{"", "mobile.js", "modules/collab-state.js", "modules/issue-panel.js", "modules/issue-mining.js", "modules/status.css", "sw.js", "icon-192.png", "icons/card-gemini-1.jpg", "icons/gemini-color.svg"} {
		r, err := http.Get(baseURL + subPath)
		if err != nil {
			t.Fatalf("GET %s: %v", subPath, err)
		}
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
		if r.StatusCode != 200 {
			t.Fatalf("expected 200 for %q over relay, got %d", subPath, r.StatusCode)
		}
		if subPath == "sw.js" && r.Header.Get("Service-Worker-Allowed") != "./" {
			t.Fatalf("expected Service-Worker-Allowed=./ on sw.js, got %q", r.Header.Get("Service-Worker-Allowed"))
		}
		etag := r.Header.Get("ETag")
		if etag == "" {
			t.Fatalf("expected ETag on %q for conditional revalidation", subPath)
		}
		condReq, _ := http.NewRequest("GET", baseURL+subPath, nil)
		condReq.Header.Set("If-None-Match", etag)
		condResp, cErr := http.DefaultClient.Do(condReq)
		if cErr != nil {
			t.Fatalf("conditional GET %s: %v", subPath, cErr)
		}
		condBody, _ := io.ReadAll(condResp.Body)
		_ = condResp.Body.Close()
		if condResp.StatusCode != http.StatusNotModified || len(condBody) != 0 {
			t.Fatalf("expected 304 empty body for %q with matching ETag %s, got status=%d bytes=%d", subPath, etag, condResp.StatusCode, len(condBody))
		}
	}

	unauthResp, err := http.Get(baseURL + "api/status?lite=1")
	if err != nil {
		t.Fatalf("unauth status: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 before pairing, got %d", unauthResp.StatusCode)
	}
	if unauthResp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("unauthenticated API must not be cached")
	}

	pairBody, _ := json.Marshal(map[string]string{"code": pairSecret})
	pairReq, _ := http.NewRequest("POST", baseURL+"api/pair", bytes.NewReader(pairBody))
	pairReq.Header.Set("Content-Type", "application/json")
	pairReq.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 Version/18.2 Mobile/15E148 Safari/604.1")
	pairResp, err := http.DefaultClient.Do(pairReq)
	if err != nil {
		t.Fatalf("POST api/pair: %v", err)
	}
	var pairData struct {
		Token      string `json:"token"`
		DeviceID   string `json:"device_id"`
		Label      string `json:"label"`
		BootTicket string `json:"boot_ticket"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&pairData)
	_ = pairResp.Body.Close()
	if pairResp.StatusCode != 200 || !strings.HasPrefix(pairData.Token, "mdev_") || pairData.Label != "iPhone" {
		t.Fatalf("unexpected pair response (%d): %+v", pairResp.StatusCode, pairData)
	}
	if !strings.Contains(pairResp.Header.Get("Set-Cookie"), "magterm_mdev=") {
		t.Fatalf("expected HttpOnly session cookie to survive relay stream, got Set-Cookie=%q", pairResp.Header.Get("Set-Cookie"))
	}

	// Existing authenticated binding can enrich display metadata without re-pairing.
	profile := func(tok, body string, want int) {
		t.Helper()
		req, _ := http.NewRequest("POST", baseURL+"api/device-profile", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("profile status=%d want=%d", resp.StatusCode, want)
		}
	}
	profile("", `{"model":"UNAUTHORIZED"}`, 401)
	profile(pairData.Token, `{"model":"Fixture Phone","platform":"iOS"}`, 200)
	profile(pairData.Token, `{"model":"","platform":""}`, 200)
	profile(pairData.Token, `{"model":"bad\u000aentry"}`, 200)
	views := listMobileDeviceViews(dir)
	if len(views) != 1 || views[0].ID != pairData.DeviceID || views[0].Label != "iPhone" || views[0].Model != "Fixture Phone" || views[0].Platform != "iOS" {
		t.Fatalf("unexpected profile projection: %+v", views)
	}

	replayResp, err := http.Post(baseURL+"api/pair", "application/json", bytes.NewReader(pairBody))
	if err != nil {
		t.Fatalf("replay pair: %v", err)
	}
	_ = replayResp.Body.Close()
	if replayResp.StatusCode == 200 {
		t.Fatalf("SECURITY FAILURE: single-use QR secret was accepted a second time!")
	}

	mfReq, _ := http.NewRequest("GET", baseURL+"manifest.webmanifest", nil)
	mfReq.Header.Set("Authorization", "Bearer "+pairData.Token)
	mfResp, err := http.DefaultClient.Do(mfReq)
	if err != nil {
		t.Fatalf("GET manifest: %v", err)
	}
	var mf struct {
		StartURL string `json:"start_url"`
	}
	_ = json.NewDecoder(mfResp.Body).Decode(&mf)
	_ = mfResp.Body.Close()
	if !strings.HasPrefix(mf.StartURL, "./?b=mboot_") {
		t.Fatalf("expected dynamic bootstrap ticket in manifest start_url, got %q", mf.StartURL)
	}
	bootCode := strings.TrimPrefix(mf.StartURL, "./?b=")

	bootBody, _ := json.Marshal(map[string]string{"boot": bootCode})
	bootResp, err := http.Post(baseURL+"api/boot", "application/json", bytes.NewReader(bootBody))
	if err != nil {
		t.Fatalf("POST api/boot: %v", err)
	}
	var bootData struct {
		Token    string `json:"token"`
		DeviceID string `json:"device_id"`
	}
	_ = json.NewDecoder(bootResp.Body).Decode(&bootData)
	_ = bootResp.Body.Close()
	if bootResp.StatusCode != 200 || bootData.DeviceID != pairData.DeviceID || bootData.Token == pairData.Token {
		t.Fatalf("expected distinct secondary session token for same device, got (%d) %+v", bootResp.StatusCode, bootData)
	}
	bootReplay, _ := http.Post(baseURL+"api/boot", "application/json", bytes.NewReader(bootBody))
	_ = bootReplay.Body.Close()
	if bootReplay.StatusCode == 200 {
		t.Fatalf("SECURITY FAILURE: single-use mboot_ ticket accepted twice!")
	}

	execBody := bytes.NewBufferString(`{"command":"id"}`)
	execReq, _ := http.NewRequest("POST", adminHTTP.URL+"/api/v1/tools/exec", execBody)
	execReq.Header.Set("Authorization", "Bearer "+pairData.Token)
	execReq.Header.Set("Content-Type", "application/json")
	execResp, err := http.DefaultClient.Do(execReq)
	if err != nil {
		t.Fatalf("exec attempt: %v", err)
	}
	_ = execResp.Body.Close()
	if execResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("SECURITY FAILURE: mobile token was not rejected on /api/v1/tools/exec (got %d)", execResp.StatusCode)
	}

	_, askRec, _, err := store.StartHumanAsk(engine.Admin, engine.HumanAskSpec{
		Node:       "local",
		Kind:       "ask",
		Prompt:     "请输入银行登录短信验证码",
		AllowInput: true,
		TTLS:       60,
	})
	if err != nil {
		t.Fatalf("create human ask: %v", err)
	}

	waitCh := make(chan string, 1)
	go func() {
		wReq, _ := http.NewRequest("GET", baseURL+"api/notice-wait?seq=0", nil)
		wReq.Header.Set("Authorization", "Bearer "+bootData.Token)
		wResp, wErr := http.DefaultClient.Do(wReq)
		if wErr != nil {
			waitCh <- "err:" + wErr.Error()
			return
		}
		defer wResp.Body.Close()
		var wData struct {
			Seq    uint64       `json:"seq"`
			Notice MobileNotice `json:"notice"`
		}
		_ = json.NewDecoder(wResp.Body).Decode(&wData)
		waitCh <- wData.Notice.Title
	}()
	time.Sleep(40 * time.Millisecond)
	tReq, _ := http.NewRequest("POST", adminHTTP.URL+"/api/v1/web-push/test", nil)
	tReq.Header.Set("Authorization", "Bearer "+adminTok)
	tResp, err := http.DefaultClient.Do(tReq)
	if err != nil {
		t.Fatalf("POST web-push/test: %v", err)
	}
	var testReceipt map[string]any
	_ = json.NewDecoder(tResp.Body).Decode(&testReceipt)
	_ = tResp.Body.Close()
	if testReceipt["push_accepted"] != float64(0) || testReceipt["paired_devices"] != float64(1) {
		t.Fatalf("false system push receipt: %v", testReceipt)
	}
	if tResp.StatusCode != 200 {
		t.Fatalf("expected 200 on web-push/test with paired mobile device, got %d", tResp.StatusCode)
	}
	select {
	case gotTitle := <-waitCh:
		if !strings.Contains(gotTitle, "手机通知测试") {
			t.Fatalf("unexpected direct notice title: %q", gotTitle)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for direct-relay mobile notice")
	}

	gateReq, _ := http.NewRequest("POST", baseURL+"api/gate", bytes.NewBufferString(`{"op":"pause"}`))
	gateReq.Header.Set("Authorization", "Bearer "+bootData.Token)
	gateReq.Header.Set("Content-Type", "application/json")
	gateResp, err := http.DefaultClient.Do(gateReq)
	if err != nil {
		t.Fatalf("POST api/gate: %v", err)
	}
	_ = gateResp.Body.Close()
	if gateResp.StatusCode != 200 || !InspectHumanGate(store).Paused {
		t.Fatalf("expected gate paused via mobile, got code=%d gate=%+v", gateResp.StatusCode, InspectHumanGate(store))
	}

	ansReq, _ := http.NewRequest("POST", baseURL+"api/asks/"+askRec.JobID+"/answer", bytes.NewBufferString(`{"approved":true,"reply":"882910"}`))
	ansReq.Header.Set("Authorization", "Bearer "+bootData.Token)
	ansReq.Header.Set("Content-Type", "application/json")
	ansResp, err := http.DefaultClient.Do(ansReq)
	if err != nil {
		t.Fatalf("POST answer: %v", err)
	}
	_ = ansResp.Body.Close()
	if ansResp.StatusCode != 200 {
		t.Fatalf("expected 200 answering human ask from phone, got %d", ansResp.StatusCode)
	}
	gotAsk, err := store.GetHumanAsk(askRec.JobID)
	if err != nil || !gotAsk.Approved || gotAsk.ReplyText != "882910" {
		t.Fatalf("expected human ask approved with reply 882910, got %+v err=%v", gotAsk, err)
	}

	offReq, _ := http.NewRequest("PUT", adminHTTP.URL+"/api/v1/mobile-remote", bytes.NewBufferString(`{"enabled":false}`))
	offReq.Header.Set("Authorization", "Bearer "+adminTok)
	offReq.Header.Set("Content-Type", "application/json")
	offResp, _ := http.DefaultClient.Do(offReq)
	_ = offResp.Body.Close()

	stOffReq, _ := http.NewRequest("GET", baseURL+"api/status?lite=1", nil)
	stOffReq.Header.Set("Authorization", "Bearer "+bootData.Token)
	stOffResp, err := http.DefaultClient.Do(stOffReq)
	if err != nil {
		t.Fatalf("status while disabled: %v", err)
	}
	_ = stOffResp.Body.Close()
	if stOffResp.StatusCode != http.StatusForbidden && stOffResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 403/502 when mobile remote disabled, got %d", stOffResp.StatusCode)
	}

	onReq, _ := http.NewRequest("PUT", adminHTTP.URL+"/api/v1/mobile-remote", bytes.NewBufferString(`{"enabled":true}`))
	onReq.Header.Set("Authorization", "Bearer "+adminTok)
	onReq.Header.Set("Content-Type", "application/json")
	onResp, _ := http.DefaultClient.Do(onReq)
	_ = onResp.Body.Close()

	for i := 0; i < 30; i++ {
		stOnReq, _ := http.NewRequest("GET", baseURL+"api/status?lite=1", nil)
		stOnReq.Header.Set("Authorization", "Bearer "+bootData.Token)
		r, e := http.DefaultClient.Do(stOnReq)
		if e == nil {
			_ = r.Body.Close()
			if r.StatusCode == 200 {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}

	delReq, _ := http.NewRequest("DELETE", adminHTTP.URL+"/api/v1/mobile-remote/devices/"+pairData.DeviceID, nil)
	delReq.Header.Set("Authorization", "Bearer "+adminTok)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE device: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != 200 {
		t.Fatalf("expected 200 deleting mobile device, got %d", delResp.StatusCode)
	}

	for _, tok := range []string{pairData.Token, bootData.Token} {
		chkReq, _ := http.NewRequest("GET", baseURL+"api/status?lite=1", nil)
		chkReq.Header.Set("Authorization", "Bearer "+tok)
		chkResp, err := http.DefaultClient.Do(chkReq)
		if err != nil {
			t.Fatalf("check revoked token: %v", err)
		}
		_ = chkResp.Body.Close()
		if chkResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("SECURITY FAILURE: revoked device token still returned %d", chkResp.StatusCode)
		}
	}
}

func TestMobileStatusLiteSkipsBootTicketAndNodes(t *testing.T) {
	st, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := SetMobileRemoteEnabled(st.Dir, true); err != nil {
		t.Fatal(err)
	}
	mobileMu.Lock()
	win := ensureMobilePairWindowLocked(st.Dir, true)
	code := win.PinCode
	mobileMu.Unlock()
	tok, _, _, err := redeemMobilePairCode(st.Dir, code, "TestAgent", "probe")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mountMobileCompanionRoutes(mux, st, "http://127.0.0.1:18780")

	call := func(path string) map[string]any {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s status %d: %s", path, w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	if _, _, err := st.AddMemo(engine.Admin, engine.MemoAddInput{Title: "fixture open issue"}); err != nil {
		t.Fatal(err)
	}
	liteResp := call("/m/api/status?lite=1&nodes=0")
	if n, ok := liteResp["open_issues"].(float64); !ok || n != 1 {
		t.Fatalf("lightweight status must include active issue count: %v", liteResp["open_issues"])
	}
	if _, hasNodes := liteResp["nodes"]; hasNodes {
		t.Fatalf("lite=1&nodes=0 should omit nodes: %v", liteResp["nodes"])
	}
	devLite, _ := liteResp["device"].(map[string]any)
	if _, hasBoot := devLite["boot_ticket"]; hasBoot {
		t.Fatalf("lite=1 should not mint boot_ticket: %v", devLite)
	}

	fullResp := call("/m/api/status")
	if _, hasNodes := fullResp["nodes"]; !hasNodes {
		t.Fatalf("full status missing nodes")
	}
	devFull, _ := fullResp["device"].(map[string]any)
	if bt, _ := devFull["boot_ticket"].(string); bt == "" {
		t.Fatalf("full status missing boot_ticket: %v", devFull)
	}
}

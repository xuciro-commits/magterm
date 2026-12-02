package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
	"magterm/internal/testfixture"
)

func extractMutualJobID(txt string) string {
	re := regexp.MustCompile(`(?:job|session)=([a-zA-Z0-9_-]+)`)
	if m := re.FindStringSubmatch(txt); len(m) == 2 {
		return m[1]
	}
	return ""
}

func TestMutualGPT1_RemoteExecOwnershipIsolation(t *testing.T) {
	remDir := t.TempDir()
	remStore, err := engine.Open(remDir)
	if err != nil {
		t.Fatal(err)
	}
	defer remStore.Close()
	_, _ = remStore.AddWorkspace(engine.Admin, engine.Workspace{Name: "remote", Root: remDir})
	remAdmin, _ := remStore.AdminToken()
	remSrv := httptest.NewServer(Server{Store: remStore, AdminToken: remAdmin, AllowRemote: true}.Handler())
	defer remSrv.Close()

	ownerJob, err := remStore.Start(engine.Admin, engine.Spec{Workspace: "remote", Command: "printf OWNER_TOP_SECRET_777; sleep 5"})
	if err != nil {
		t.Fatal(err)
	}
	defer remStore.Cancel(engine.Admin, ownerJob.ID)

	hubDir := t.TempDir()
	hubStore, err := engine.Open(hubDir)
	if err != nil {
		t.Fatal(err)
	}
	defer hubStore.Close()
	_, _ = hubStore.AddWorkspace(engine.Admin, engine.Workspace{Name: "wsA", Root: hubDir})
	_, _ = hubStore.AddWorkspace(engine.Admin, engine.Workspace{Name: "wsB", Root: hubDir})
	if _, err := hubStore.AddNode(engine.Admin, engine.NodeCreate{
		Name: "remote-box", Mode: "direct", URL: remSrv.URL, Token: remAdmin, DefaultCwd: remDir,
	}); err != nil {
		t.Fatal(err)
	}

	tokA, _ := hubStore.NewClientWithGrants(engine.Admin, "client-a", "wsA", engine.ClientGrants{AllowedNodes: []string{"remote-box"}})
	tokB, _ := hubStore.NewClientWithGrants(engine.Admin, "client-b", "wsB", engine.ClientGrants{AllowedNodes: []string{"remote-box"}})
	pA, _ := hubStore.Auth(tokA, "")
	pB, _ := hubStore.Auth(tokB, "")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	repA, err := Local(hubStore, pA)(ctx, "exec", json.RawMessage(`{"node":"remote-box","workspace":"remote","command":"printf CLIENT_A_SECRET_42; sleep 5","yield_ms":150}`))
	if err != nil {
		t.Fatalf("client A exec failed: %v", err)
	}
	jobAID := extractMutualJobID(repA.Text)
	if jobAID == "" {
		t.Fatalf("missing job id from client A reply: %s", repA.Text)
	}
	defer Local(hubStore, pA)(ctx, "io", json.RawMessage(`{"node":"remote-box","id":"`+jobAID+`","signal":"SIGKILL"}`))

	jobsB, err := Local(hubStore, pB)(ctx, "jobs", json.RawMessage(`{"node":"remote-box"}`))
	if err == nil && (strings.Contains(jobsB.Text, jobAID) || strings.Contains(jobsB.Text, ownerJob.ID)) {
		t.Fatalf("isolation broken: client-b listed remote jobs (%s)", jobsB.Text)
	}
	if ioB, ioErr := Local(hubStore, pB)(ctx, "io", json.RawMessage(`{"node":"remote-box","id":"`+jobAID+`","signal":"SIGKILL","yield_ms":200}`)); ioErr == nil && !ioB.IsError {
		t.Fatalf("isolation broken: client-b read/killed client-a job: %+v", ioB)
	}
}

func TestMutualGPT2_RequestIDCrossCommandAndPrimitiveCollisionBlocked(t *testing.T) {
	dir := t.TempDir()
	st, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, _ = st.AddWorkspace(engine.Admin, engine.Workspace{Name: "default", Root: dir})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	disp := Local(st, engine.Admin)

	r1, err := disp(ctx, "exec", json.RawMessage(`{"workspace":"default","command":"printf SAFE_FIRST","request_id":"dup-req-1"}`))
	if err != nil || !strings.Contains(r1.Text, "SAFE_FIRST") {
		t.Fatalf("first exec failed: %+v %v", r1, err)
	}
	r2, err := disp(ctx, "exec", json.RawMessage(`{"workspace":"default","command":"printf DIFFERENT_SECOND","request_id":"dup-req-1"}`))
	if err == nil && !r2.IsError && !strings.Contains(r2.Text, "DIFFERENT_SECOND") {
		t.Fatalf("request_id collision: different exec silently returned first job (%q)", r2.Text)
	}
	sOpen, sErr := disp(ctx, "session", json.RawMessage(`{"workspace":"default","action":"open","command":"pwd","request_id":"dup-req-1"}`))
	if sErr == nil && !sOpen.IsError {
		t.Fatalf("request_id collision: session(open) silently reused exited exec job (%q)", sOpen.Text)
	}
}

func TestMutualGPT3_NearbyPairingZeroRelayAndOfflineLAN(t *testing.T) {
	if !hostAllowsPrivateSelfDial() {
		t.Skip("private IPv4 self-dial blocked by host firewall or container")
	}
	ctrl, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ctrl.Close()
	ep, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ep.Close()
	_ = ctrl.SetNearbyEnabled(true)
	_ = ep.SetNearbyEnabled(true)

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	epPair := NewNearbyPairing(ctx, ep)
	defer epPair.Close()
	code, _, err := epPair.Open()
	if err != nil {
		t.Fatalf("ep Open failed: %v", err)
	}
	pairedNode, pairErr := (Server{Store: ctrl}).PairNearby(ctx, code, "LAN Peer")
	if pairErr != nil {
		t.Fatalf("PairNearby without relay.url failed: %v", pairErr)
	}

	rawBundle, err := os.ReadFile(joinedStatePath(ep.Dir))
	if err != nil {
		t.Fatal(err)
	}
	var jb JoinBundle
	if err := json.Unmarshal(rawBundle, &jb); err != nil {
		t.Fatal(err)
	}

	if os.Getenv("MAGTERM_TEST_MDNS") != "1" {
		return
	}
	agentCtx, stopAgent := context.WithCancel(ctx)
	defer stopAgent()
	go func() { _ = ServeRelayBundle(agentCtx, ep, jb, nil) }()

	var online bool
	for range 25 {
		probeCtx, probeCancel := context.WithTimeout(ctx, 800*time.Millisecond)
		view := ctrl.ProbeOneNode(probeCtx, pairedNode)
		probeCancel()
		if view.Online {
			online = true
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	if !online {
		t.Fatalf("offline LAN paired endpoint never came online without WAN relay")
	}
}

func TestMutualGPT4_LocalExecCallerCancelPreservesCreatedJobID(t *testing.T) {
	dir := t.TempDir()
	st, err := engine.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, _ = st.AddWorkspace(engine.Admin, engine.Workspace{Name: "default", Root: dir})

	callCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()

	rep, err := Local(st, engine.Admin)(callCtx, "exec", json.RawMessage(`{"workspace":"default","command":"sleep 3","yield_ms":4000}`))
	jobs, _ := st.JobsByNode(engine.Admin, "local")
	for _, j := range jobs {
		_, _ = st.Cancel(engine.Admin, j.ID)
	}
	if len(jobs) == 1 {
		gotID := extractMutualJobID(rep.Text)
		if gotID == "" && rep.Structured != nil {
			gotID, _ = rep.Structured["job"].(string)
		}
		if gotID == "" && err != nil {
			gotID = extractMutualJobID(err.Error())
		}
		if gotID != jobs[0].ID {
			t.Fatalf("job %s running in background yet reply/error dropped job ID: rep=%+v err=%v", jobs[0].ID, rep, err)
		}
	}
}

func startMutualPolyAgent(t *testing.T, scriptKey string) (*engine.Store, string, func()) {
	t.Helper()
	hub := relay.NewHub()
	relaySrv := httptest.NewServer(hub.HTTPHandler("test"))
	ctrlStore, err := engine.Open(t.TempDir())
	if err != nil {
		relaySrv.Close()
		t.Fatal(err)
	}
	adminTok, _ := ctrlStore.AdminToken()
	ctrlGW := Server{Store: ctrlStore, AdminToken: adminTok}
	_ = ctrlStore.SetRelayAddress(relaySrv.URL)

	nodeName := "poly-" + strings.TrimSuffix(scriptKey, "_cmd")
	minted, err := ctrlGW.MintRelayJoin(engine.Admin, nodeName, nodeName, "", "")
	if err != nil {
		ctrlStore.Close()
		relaySrv.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	proc := exec.CommandContext(ctx, "/bin/sh", "-c", minted[scriptKey].(string))
	if err := proc.Start(); err != nil {
		cancel()
		ctrlStore.Close()
		relaySrv.Close()
		t.Fatal(err)
	}
	n, _ := ctrlStore.Node(nodeName)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pctx, pcancel := context.WithTimeout(ctx, 800*time.Millisecond)
		v := ctrlStore.ProbeOneNode(pctx, n)
		pcancel()
		if v.Online {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	cleanup := func() {
		cancel()
		if proc.Process != nil {
			_ = proc.Process.Kill()
			_, _ = proc.Process.Wait()
		}
		ctrlStore.Close()
		relaySrv.Close()
	}
	return ctrlStore, nodeName, cleanup
}

func TestMutualGPT6_7_PolyAgentPreSpawnAndStdinBoundaries(t *testing.T) {
	t.Run("node", func(t *testing.T) {
		ctrlStore, nodeName, cleanup := startMutualPolyAgent(t, "node_cmd")
		defer cleanup()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		disp := Local(ctrlStore, engine.Admin)
		r1, err1 := disp(ctx, "exec", json.RawMessage(`{"node":"`+nodeName+`","argv":[],"request_id":"js-poison-1"}`))
		eff1 := r1.Effect
		if err1 != nil && eff1 == "" {
			eff1 = engine.ErrorEffect(err1)
		}
		r2, err2 := disp(ctx, "exec", json.RawMessage(`{"node":"`+nodeName+`","command":"printf JS_RECOVERED","request_id":"js-poison-1"}`))
		if eff1 != engine.EffectNone || err2 != nil || r2.IsError || !strings.Contains(r2.Text, "JS_RECOVERED") {
			t.Fatalf("poly_agent.js pre-spawn eff=%q (err1=%v r1=%+v), retry r2=%+v err2=%v", eff1, err1, r1, r2, err2)
		}
	})

	t.Run("python", func(t *testing.T) {
		ctrlStore, nodeName, cleanup := startMutualPolyAgent(t, "python_cmd")
		defer cleanup()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		disp := Local(ctrlStore, engine.Admin)

		marker := filepath.Join(t.TempDir(), "side_effect_ran.txt")
		_, _ = disp(ctx, "exec", json.RawMessage(`{"node":"`+nodeName+`","command":"printf EXECUTED > `+marker+`","stdin_base64":"!!!NOT_BASE64!!!","request_id":"py-poison-1"}`))
		time.Sleep(150 * time.Millisecond)
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Fatalf("poly_agent.py spawned real process BEFORE validating stdin_base64")
		}
		bigStdin := strings.Repeat("A", 256*1024)
		r2, err2 := disp(ctx, "exec", json.RawMessage(`{"node":"`+nodeName+`","argv":["/bin/sh", "-c", ":"],"stdin":"`+bigStdin+`","request_id":"py-broken-pipe"}`))
		if err2 != nil || r2.IsError {
			t.Fatalf("poly_agent.py treated clean exit=0 with unread large stdin as failure: r2=%+v err2=%v", r2, err2)
		}
	})
}

func TestMutualGPT8_9_10_PortPreviewChildReapCookiesAndSSHReopen(t *testing.T) {
	// 8: Two-hop deleted child reaped
	leafSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, e := r.Cookie("csrftoken"); e == nil {
			_, _ = w.Write([]byte("csrf=" + c.Value))
			return
		}
		_, _ = w.Write([]byte("leaf-ok"))
	}))
	defer leafSrv.Close()
	leafURL, _ := url.Parse(leafSrv.URL)
	leafPort, _ := strconv.Atoi(leafURL.Port())

	sshPort, key, cfg, root := testfixture.StartEphemeralSSHD(t)
	subStore, _ := engine.Open(t.TempDir())
	defer subStore.Close()
	_, _ = subStore.AddNode(engine.Admin, engine.NodeCreate{
		Name: "leaf", Mode: "ssh", SSHTarget: "testbox", SSHPort: sshPort, SSHIdentity: key, SSHConfig: cfg, DefaultCwd: root,
	})
	subTok, _ := subStore.AdminToken()
	subGW := httptest.NewServer(Server{Store: subStore, AdminToken: subTok, AllowRemote: true}.Handler())
	defer subGW.Close()

	rootStore, _ := engine.Open(t.TempDir())
	defer rootStore.Close()
	_, _ = rootStore.AddNode(engine.Admin, engine.NodeCreate{Name: "subgw", Mode: "direct", URL: subGW.URL, Token: subTok, Tags: []string{"role:gateway"}})

	mgr := NewPortPreviews(rootStore)
	defer mgr.Close()
	p, err := mgr.Start(context.Background(), "subgw/leaf", leafPort)
	if err != nil {
		t.Fatalf("Start two-hop preview failed: %v", err)
	}

	// 9: Client-side document.cookie forwarded cleanly
	jar, _ := cookiejar.New(nil)
	pu, _ := url.Parse(p.URL)
	hc := &http.Client{
		Jar: jar,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", pu.Port()))
			},
		},
	}
	r0, err := hc.Get(p.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = r0.Body.Close()
	rootPreviewURL := &url.URL{Scheme: "http", Host: pu.Host, Path: "/"}
	jar.SetCookies(rootPreviewURL, []*http.Cookie{{Name: "csrftoken", Value: "spa-token-123", Path: "/"}})
	r1, err := hc.Get(rootPreviewURL.String() + "submit")
	if err != nil {
		t.Fatal(err)
	}
	var buf [32]byte
	nRead, _ := r1.Body.Read(buf[:])
	_ = r1.Body.Close()
	if string(buf[:nRead]) != "csrf=spa-token-123" {
		t.Fatalf("client-side cookie stripped: got %q", string(buf[:nRead]))
	}

	_ = subStore.DeleteNode(engine.Admin, "leaf")
	time.Sleep(2400 * time.Millisecond)
	if rem := mgr.List(); len(rem) != 0 {
		t.Fatalf("deleted two-hop child preview remained active: %+v", rem)
	}

	// 10: SSH non-HEAD server + /reopen endpoint
	rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer rawLn.Close()
	go func() {
		for {
			c, e := rawLn.Accept()
			if e != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				line, _ := br.ReadString('\n')
				if strings.HasPrefix(line, "HEAD ") {
					return
				}
				_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"))
			}(c)
		}
	}()
	wsPort := rawLn.Addr().(*net.TCPAddr).Port
	_, _ = rootStore.AddNode(engine.Admin, engine.NodeCreate{
		Name: "ssh-dev", Mode: "ssh", SSHTarget: "testbox", SSHPort: sshPort, SSHIdentity: key, SSHConfig: cfg, DefaultCwd: root,
	})
	rootAdmin, _ := rootStore.AdminToken()
	ctrl := httptest.NewServer(Server{Store: rootStore, AdminToken: rootAdmin, Previews: mgr}.Handler())
	defer ctrl.Close()

	sshPrev, sshErr := mgr.Start(context.Background(), "ssh-dev", wsPort)
	if sshErr != nil {
		t.Fatalf("SSH preview rejected non-HEAD server: %v", sshErr)
	}
	req, _ := http.NewRequest(http.MethodPost, ctrl.URL+"/api/v1/port-previews/"+sshPrev.ID+"/reopen", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+rootAdmin)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("reopen endpoint failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()
}

package gateway

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
	"magterm/internal/testfixture"
)

func assertPortPreview(t *testing.T, st *engine.Store, node string, revokeChild ...func()) {
	t.Helper()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, c := range r.Cookies() {
			if strings.HasPrefix(c.Name, previewCookiePrefix) {
				t.Error("preview credential leaked to upstream")
			}
		}
		if r.URL.Path == "/ws" {
			c, rw, e := w.(http.Hijacker).Hijack()
			if e != nil {
				t.Error(e)
				return
			}
			defer c.Close()
			accept := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(accept[:]))
			if e = rw.Flush(); e != nil {
				return
			}
			var frame [8]byte
			if _, e = io.ReadFull(rw, frame[:]); e != nil {
				return
			}
			if frame[0] != 0x81 || frame[1] != 0x82 {
				t.Error("bad websocket frame")
				return
			}
			_, _ = c.Write([]byte{0x81, 2, frame[6] ^ frame[2], frame[7] ^ frame[3]})
			_, _ = io.Copy(io.Discard, c)
			return
		}
		_, _ = fmt.Fprintf(w, "preview:%s?%s", r.URL.Path, r.URL.RawQuery)
	}))
	defer target.Close()
	u, _ := url.Parse(target.URL)
	port, _ := strconv.Atoi(u.Port())
	manager := NewPortPreviews(st)
	defer manager.Close()
	admin, _ := st.AdminToken()
	control := httptest.NewServer(Server{Store: st, AdminToken: admin, Previews: manager}.Handler())
	defer control.Close()
	payload, _ := json.Marshal(map[string]any{"node": node, "port": port})
	create := func(token string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodPost, control.URL+"/api/v1/port-previews", strings.NewReader(string(payload)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		return http.DefaultClient.Do(req)
	}
	if r, e := create(""); e != nil || r.StatusCode != 401 {
		t.Fatalf("unauthenticated create: %v %v", r, e)
	} else {
		r.Body.Close()
	}
	r, e := create(admin)
	if e != nil {
		t.Fatal(e)
	}
	var p PortPreview
	if e = json.NewDecoder(r.Body).Decode(&p); e != nil || r.StatusCode != 200 || p.URL == "" {
		t.Fatalf("create status %d preview %+v err %v", r.StatusCode, p, e)
	}
	r.Body.Close()
	entry, _ := url.Parse(p.URL)
	origin := entry.Scheme + "://" + entry.Host
	hc := &http.Client{Timeout: 5 * time.Second, Transport: previewTestTransport()}
	if r, e = hc.Get(origin + "/"); e != nil || r.StatusCode != 403 {
		t.Fatalf("unauthenticated preview: %v %v", r, e)
	} else {
		r.Body.Close()
	}
	jar, _ := cookiejar.New(nil)
	hc.Jar = jar
	r, e = hc.Get(p.URL)
	if e != nil {
		t.Fatal(e)
	}
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != 200 || string(body) != "preview:/?" {
		t.Fatalf("entry status %d body %q", r.StatusCode, body)
	}
	r, e = hc.Get(p.URL)
	if e != nil || r.StatusCode != 403 {
		t.Fatalf("entry replay: %v %v", r, e)
	} else {
		r.Body.Close()
	}
	r, e = hc.Get(origin + "/assets/app.js?v=1")
	if e != nil {
		t.Fatal(e)
	}
	body, _ = io.ReadAll(r.Body)
	r.Body.Close()
	if string(body) != "preview:/assets/app.js?v=1" {
		t.Fatalf("asset path: %q", body)
	}
	bad, _ := http.NewRequest(http.MethodPost, origin+"/", nil)
	bad.Header.Set("Origin", "https://other.test")
	r, e = hc.Do(bad)
	if e != nil || r.StatusCode != 403 {
		t.Fatalf("cross-origin: %v %v", r, e)
	} else {
		r.Body.Close()
	}
	req, _ := http.NewRequest(http.MethodGet, origin+"/ws", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Origin", origin)
	wsCtx, cancelWS := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWS()
	req = req.WithContext(wsCtx)
	wsClient := &http.Client{Jar: jar, Transport: previewTestTransport()}
	r, e = wsClient.Do(req)
	if e != nil || r.StatusCode != 101 {
		t.Fatalf("websocket status %v err=%v", r, e)
	}
	ws, ok := r.Body.(io.ReadWriteCloser)
	if !ok {
		t.Fatal("upgrade not duplex")
	}
	defer ws.Close()
	if _, e = ws.Write([]byte{0x81, 0x82, 1, 2, 3, 4, 'o' ^ 1, 'k' ^ 2}); e != nil {
		t.Fatal(e)
	}
	b := make([]byte, 4)
	if _, e = io.ReadFull(ws, b); e != nil || string(b) != string([]byte{0x81, 2, 'o', 'k'}) {
		t.Fatalf("websocket echo %v %v", b, e)
	}
	if len(revokeChild) > 0 {
		revokeChild[0]()
		if _, e = ws.Read(b); e == nil {
			t.Fatal("removed child websocket remained open")
		}
		r, e = hc.Get(origin + "/")
		if e == nil {
			defer r.Body.Close()
			if r.StatusCode == 200 {
				t.Fatal("removed child still accessible")
			}
		}
		deadline := time.Now().Add(5 * time.Second)
		for len(manager.List()) != 0 && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if len(manager.List()) != 0 {
			t.Fatal("removed child preview remained in list")
		}
		return
	}
	revoke, _ := http.NewRequest(http.MethodDelete, control.URL+"/api/v1/port-previews/"+p.ID, nil)
	revoke.Header.Set("Authorization", "Bearer "+admin)
	r, e = http.DefaultClient.Do(revoke)
	if e != nil || r.StatusCode != 200 {
		t.Fatalf("revoke %v %v", r, e)
	} else {
		r.Body.Close()
	}
	if _, e = ws.Read(b); e == nil {
		t.Fatal("revoked websocket still open")
	}
	if len(manager.List()) != 0 {
		t.Fatal("preview not removed")
	}
	t.Logf("%s: HTTP, asset, websocket, one-time entry and revoke passed", node)
}

func TestLocalPortPreview(t *testing.T) {
	st, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	assertPortPreview(t, st, "local")
}

func TestSSHPortPreview(t *testing.T) {
	port, key, cfg, root := testfixture.StartEphemeralSSHD(t)
	st, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	n, e := st.AddNode(engine.Admin, engine.NodeCreate{Name: "ssh-preview", Mode: "ssh", SSHTarget: "testbox", SSHPort: port, SSHIdentity: key, SSHConfig: cfg, DefaultCwd: root})
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if v := st.ProbeOneNode(ctx, n); !v.Online {
		t.Fatalf("ssh fixture not online %+v", v)
	}
	assertPortPreview(t, st, n.Name)
}

// An old relay that omits candidates must still carry the same raw preview
// tunnel. Use a real blind relay and endpoint, not a proxy success stub.
func candidateFreeRelay(t *testing.T) *httptest.Server {
	return httptest.NewServer(candidateFreeRelayHandler(t))
}

func candidateFreeRelayHandler(t *testing.T) http.Handler {
	t.Helper()
	hub := relay.NewHub()
	handler := hub.HTTPHandler("test")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/agents" {
			handler.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != 200 {
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		var agents []relay.AgentView
		if e := json.Unmarshal(rec.Body.Bytes(), &agents); e != nil {
			t.Error(e)
			http.Error(w, "test error", 500)
			return
		}
		for i := range agents {
			agents[i].Candidates = nil
		}
		write(w, 200, agents)
	})
}

func TestRelayOnlyPortPreview(t *testing.T) {
	srv := candidateFreeRelay(t)
	defer srv.Close()
	ctrl, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer ctrl.Close()
	ep, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer ep.Close()
	minted, e := (Server{Store: ctrl}).MintRelayJoin(engine.Admin, "relay-preview", "relay-preview", srv.URL, "")
	if e != nil {
		t.Fatal(e)
	}
	jb, _, _, e := DecodeJoinBundle(minted["bundle"].(string))
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); _ = ServeRelayBundle(ctx, ep, jb, nil) }()
	defer func() { cancel(); <-done }()
	n, e := ctrl.Node("relay-preview")
	if e != nil {
		t.Fatal(e)
	}
	for {
		v := ctrl.ProbeOneNode(ctx, n)
		if v.Online {
			if v.Path.Transport != "relay" {
				t.Fatalf("unexpected direct path %+v", v.Path)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("relay-only endpoint offline")
		case <-time.After(25 * time.Millisecond):
		}
	}
	assertNativeConnectionReuse(t, ctx, ctrl, n)
	assertMixedRelayLanes(t, ctx, ctrl, n)
	assertTaskContract(t, ctx, ctrl, n.Name, "remote")
	assertPortPreview(t, ctrl, n.Name)
}

func previewTestTransport() *http.Transport {
	return &http.Transport{ResponseHeaderTimeout: 3 * time.Second, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		h, p, e := net.SplitHostPort(addr)
		if e != nil {
			return nil, e
		}
		if strings.HasSuffix(h, ".localhost") {
			addr = net.JoinHostPort("127.0.0.1", p)
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
}

func TestPreviewCookieIsolationAndReuse(t *testing.T) {
	st, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	var connections atomic.Int32
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") == "" && r.URL.Path == "/login" {
			http.SetCookie(w, &http.Cookie{Name: "app_session", Value: "private-app", Domain: "localhost", Path: "/", HttpOnly: true})
		}
		if r.URL.Path == "/cookie" {
			fmt.Fprint(w, r.Header.Get("Cookie"))
			return
		}
		fmt.Fprint(w, "ok")
	}))
	target.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	target.Start()
	defer target.Close()
	u, _ := url.Parse(target.URL)
	port, _ := strconv.Atoi(u.Port())
	m := NewPortPreviews(st)
	defer m.Close()
	a, e := m.Start(context.Background(), "local", port)
	if e != nil {
		t.Fatal(e)
	}
	b, e := m.Start(context.Background(), "local", port)
	if e != nil {
		t.Fatal(e)
	}
	au, _ := url.Parse(a.URL)
	bu, _ := url.Parse(b.URL)
	if au.Hostname() == bu.Hostname() || au.Hostname() == "127.0.0.1" {
		t.Fatal("preview cookie hosts are not unique")
	}
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar, Transport: previewTestTransport(), Timeout: 3 * time.Second}
	defer hc.CloseIdleConnections()
	jar.SetCookies(u, []*http.Cookie{{Name: "foreign", Value: "private-unrelated", Path: "/"}})
	get := func(raw string) string {
		r, e := hc.Get(raw)
		if e != nil {
			t.Fatal(e)
		}
		defer r.Body.Close()
		data, e := io.ReadAll(r.Body)
		if e != nil || r.StatusCode != 200 {
			t.Fatalf("status=%d body=%s err=%v", r.StatusCode, data, e)
		}
		return string(data)
	}
	get(a.URL)
	get(b.URL)
	originA := "http://" + au.Host
	originB := "http://" + bu.Host
	get(originA + "/login")
	jar.SetCookies(au, []*http.Cookie{{Name: "csrftoken", Value: "spa-token-123", Path: "/"}, {Name: "MT_PREVIEW_fake", Value: "reserved", Path: "/"}})
	if got := get(originA + "/cookie"); !strings.Contains(got, "app_session=private-app") || !strings.Contains(got, "csrftoken=spa-token-123") || strings.Contains(got, "reserved") || strings.Contains(got, "private-unrelated") {
		t.Fatalf("unexpected upstream cookies %q", got)
	}
	if got := get(originB + "/cookie"); got != "" {
		t.Fatalf("cross-preview cookie %q", got)
	}
	if rows := m.List(); len(rows) != 2 || rows[0].URL == "" || rows[1].URL == "" {
		t.Fatal("missing reopen URL")
	}
	newEntry, e := m.Reopen(a.ID)
	if e != nil {
		t.Fatal(e)
	}
	if newEntry.URL == a.URL {
		t.Fatal("reissued identical entry")
	}
	get(newEntry.URL)
	before := connections.Load()
	for range 20 {
		get(originA + "/asset.js")
	}
	if delta := connections.Load() - before; delta > 1 {
		t.Fatalf("sequential static resources redialed %d times", delta)
	}
	t.Logf("distinct host-only cookies, 20 sequential assets reused upstream connection")
}
func TestPreviewClosedSSHPort(t *testing.T) {
	sshPort, key, cfg, root := testfixture.StartEphemeralSSHD(t)
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddNode(engine.Admin, engine.NodeCreate{Name: "ssh-review", Mode: "ssh", SSHTarget: "testbox", SSHPort: sshPort, SSHIdentity: key, SSHConfig: cfg, DefaultCwd: root})
	if e != nil {
		t.Fatal(e)
	}
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	m := NewPortPreviews(s)
	defer m.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, e = m.Start(ctx, "ssh-review", port); e == nil {
		t.Fatal("closed target port incorrectly authorized")
	}
	if len(m.List()) != 0 {
		t.Fatal("failed probe left a preview")
	}
}

// An HTTP service may deliberately never answer HEAD. TCP channel acceptance
// must not write an HTTP request before the user's browser does.
func TestSSHPreviewDoesNotProbeHTTPHead(t *testing.T) {
	sshPort, key, cfg, root := testfixture.StartEphemeralSSHD(t)
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddNode(engine.Admin, engine.NodeCreate{Name: "ssh-stream", Mode: "ssh", SSHTarget: "testbox", SSHPort: sshPort, SSHIdentity: key, SSHConfig: cfg, DefaultCwd: root}); e != nil {
		t.Fatal(e)
	}
	var requests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method == http.MethodHead {
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/stream" {
			fmt.Fprint(w, "stream-ok")
			return
		}
		http.NotFound(w, r)
	}))
	defer target.Close()
	u, _ := url.Parse(target.URL)
	port, _ := strconv.Atoi(u.Port())
	m := NewPortPreviews(s)
	defer m.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	v, e := m.Start(ctx, "ssh-stream", port)
	if e != nil {
		t.Fatal(e)
	}
	if requests.Load() != 0 {
		t.Fatal("preview sent application request")
	}
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar, Transport: previewTestTransport(), Timeout: 5 * time.Second}
	defer hc.CloseIdleConnections()
	r, e := hc.Get(v.URL)
	if e != nil {
		t.Fatal(e)
	}
	r.Body.Close()
	p, _ := url.Parse(v.URL)
	r, e = hc.Get("http://" + p.Host + "/stream")
	if e != nil {
		t.Fatal(e)
	}
	b, e := io.ReadAll(r.Body)
	r.Body.Close()
	if e != nil || string(b) != "stream-ok" {
		t.Fatalf("stream=%q err=%v", b, e)
	}
}

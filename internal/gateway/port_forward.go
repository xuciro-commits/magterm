package gateway

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"magterm/internal/engine"
)

const previewTTL = 30 * time.Minute
const previewUpgrade = "magterm-port"
const previewCookiePrefix = "mt_preview_"

type PortPreview struct {
	ID        string `json:"id"`
	Node      string `json:"node"`
	Port      int    `json:"port"`
	URL       string `json:"url,omitempty"`
	ExpiresAt int64  `json:"expires_at"`
	Opened    bool   `json:"opened,omitempty"`
}
type PortPreviews struct {
	store  *engine.Store
	mu     sync.Mutex
	rows   map[string]*previewSession
	closed bool
}
type previewSession struct {
	info      PortPreview
	server    *http.Server
	transport *http.Transport
	cancel    context.CancelFunc
	active    map[net.Conn]struct{}
	closed    bool
	mu        sync.Mutex
	stop      sync.Once
	used      atomic.Bool
	entryMu   sync.Mutex
	entryKey  string
	entryURL  string
}

func NewPortPreviews(s *engine.Store) *PortPreviews {
	return &PortPreviews{store: s, rows: map[string]*previewSession{}}
}

// Track hijacked WebSockets as well as ordinary HTTP connections. Close
// removes the connection immediately, rather than retaining it until expiry.
type previewListener struct {
	net.Listener
	p *previewSession
}
type previewConn struct {
	net.Conn
	p    *previewSession
	once sync.Once
}

func (c *previewConn) Close() error {
	e := c.Conn.Close()
	c.once.Do(func() { c.p.mu.Lock(); delete(c.p.active, c); c.p.mu.Unlock() })
	return e
}
func (l *previewListener) Accept() (net.Conn, error) {
	raw, e := l.Listener.Accept()
	if e != nil {
		return nil, e
	}
	c := &previewConn{Conn: raw, p: l.p}
	l.p.mu.Lock()
	if l.p.closed {
		l.p.mu.Unlock()
		raw.Close()
		return nil, net.ErrClosed
	}
	l.p.active[c] = struct{}{}
	l.p.mu.Unlock()
	return c, nil
}
func (m *PortPreviews) Close() {
	m.mu.Lock()
	m.closed = true
	rows := m.rows
	m.rows = map[string]*previewSession{}
	m.mu.Unlock()
	for _, p := range rows {
		p.close()
	}
}
func (p *previewSession) close() {
	p.stop.Do(func() {
		p.cancel()
		_ = p.server.Close()
		p.transport.CloseIdleConnections()
		p.mu.Lock()
		p.closed = true
		conns := make([]net.Conn, 0, len(p.active))
		for c := range p.active {
			conns = append(conns, c)
		}
		p.mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
}
func (m *PortPreviews) stopOne(id string) bool {
	m.mu.Lock()
	p := m.rows[id]
	delete(m.rows, id)
	m.mu.Unlock()
	if p == nil {
		return false
	}
	p.close()
	return true
}
func (m *PortPreviews) List() []PortPreview {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]PortPreview, 0, len(m.rows))
	for _, p := range m.rows {
		out = append(out, p.info)
	}
	return out
}

func (m *PortPreviews) Reopen(id string) (PortPreview, error) {
	m.mu.Lock()
	p := m.rows[id]
	m.mu.Unlock()
	if p == nil {
		return PortPreview{}, engine.ErrNotFound
	}
	k, e := engine.Random(32)
	if e != nil {
		return PortPreview{}, e
	}
	p.entryMu.Lock()
	defer p.entryMu.Unlock()
	p.entryKey = k
	p.used.Store(false)
	out := p.info
	out.URL = p.entryURL + "?key=" + k
	return out, nil
}

func validPreviewPort(port int) bool { return port > 0 && port <= 65535 }
func portAddress(port int) string    { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

type readerConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *readerConn) Read(b []byte) (int, error) { return c.r.Read(b) }

type processConn struct {
	net.Conn
	cmd  *exec.Cmd
	once sync.Once
}

func (c *processConn) Close() error {
	c.once.Do(func() {
		_ = c.Conn.Close()
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
	})
	return nil
}

// openPinnedDevicePort connects only to the selected device loopback port.
func openPinnedDevicePort(ctx context.Context, store *engine.Store, node string, port int, identity, childIdentity string) (net.Conn, error) {
	if !validPreviewPort(port) {
		return nil, errors.New("无效预览端口")
	}
	if isLocalNode(node) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", portAddress(port))
	}
	parent, child, routed := splitDeviceRoute(node)
	if routed {
		node = parent
	}
	n, e := store.Node(node)
	if e != nil {
		return nil, e
	}
	if identity != "" && n.Identity != identity {
		return nil, engine.ErrDenied
	}
	if routed && (!n.IsGateway() || childIdentity == "") {
		return nil, engine.ErrDenied
	}
	if n.IsNativeSSH() {
		if routed {
			return nil, engine.ErrDenied
		}
		if e = ctx.Err(); e != nil {
			return nil, e
		}
		a, b := net.Pipe()
		args := append([]string{"-vv", "-o", "ControlMaster=no", "-o", "ControlPath=none"}, store.Mux.MuxArgs(n, false)...)
		args = append(args, "-W", portAddress(port), n.SSHTarget)
		cmd := exec.Command("ssh", args...)
		cmd.Stdin = b
		cmd.Stdout = b
		stderr, err := cmd.StderrPipe()
		if err != nil {
			a.Close()
			b.Close()
			return nil, err
		}
		cmd.WaitDelay = time.Second
		if e = cmd.Start(); e != nil {
			a.Close()
			b.Close()
			return nil, e
		}
		pc := &processConn{Conn: a, cmd: cmd}
		ready := make(chan error, 1)
		go func() {
			sc := bufio.NewScanner(stderr)
			confirmed := false
			for sc.Scan() {
				line := sc.Text()
				if !confirmed && strings.Contains(line, "open confirm") {
					confirmed = true
					ready <- nil
				}
			}
			if !confirmed {
				ready <- errors.New("SSH 目标 TCP 通道未建立")
			}
		}()
		go func() { _ = cmd.Wait(); _ = b.Close() }()
		select {
		case err := <-ready:
			if err != nil {
				pc.Close()
				return nil, err
			}
			return pc, nil
		case <-ctx.Done():
			pc.Close()
			return nil, ctx.Err()
		}
	}
	base, token, e := store.ResolvePinnedNodeEndpoint(n)
	if e != nil {
		return nil, e
	}
	u, e := url.Parse(base)
	if e != nil {
		return nil, e
	}
	var conn net.Conn
	if n.IsRelay() {
		client := store.NodeHTTPClient(n, 5*time.Second)
		conn, e = client.Transport.(*http.Transport).DialContext(ctx, "tcp", u.Host)
	} else {
		addr := u.Host
		if u.Port() == "" {
			p := "80"
			if u.Scheme == "https" {
				p = "443"
			}
			addr = net.JoinHostPort(u.Hostname(), p)
		}
		if u.Scheme == "https" {
			conn, e = (&tls.Dialer{Config: &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}}).DialContext(ctx, "tcp", addr)
		} else {
			conn, e = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		}
	}
	if e != nil {
		return nil, e
	}
	success := false
	defer func() {
		if !success {
			_ = conn.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	target := strings.TrimRight(u.Path, "/") + "/api/v1/preview-stream/" + strconv.Itoa(port)
	if routed {
		target += "?node=" + url.QueryEscape(child) + "&identity=" + url.QueryEscape(childIdentity)
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, u.Scheme+"://"+u.Host+target, nil)
	if e != nil {
		return nil, e
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", previewUpgrade)
	if e = req.Write(conn); e != nil {
		return nil, e
	}
	br := bufio.NewReader(conn)
	resp, e := http.ReadResponse(br, req)
	if e != nil {
		return nil, e
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || !strings.EqualFold(resp.Header.Get("Upgrade"), previewUpgrade) {
		return nil, fmt.Errorf("目标设备拒绝端口预览 (HTTP %d)", resp.StatusCode)
	}
	if e = ctx.Err(); e != nil {
		return nil, e
	}
	_ = conn.SetDeadline(time.Time{})
	success = true
	return &readerConn{Conn: conn, r: br}, nil
}

func previewMAC(key []byte, kind, id string, expires int64) string {
	h := hmac.New(sha256.New, key)
	fmt.Fprintf(h, "magterm-preview-v1|%s|%s|%d", kind, id, expires)
	return hex.EncodeToString(h.Sum(nil))
}
func equalSecret(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func (m *PortPreviews) Start(ctx context.Context, node string, port int) (PortPreview, error) {
	if !validPreviewPort(port) {
		return PortPreview{}, errors.New("端口必须为 1–65535")
	}
	if isLocalNode(node) {
		node = "local"
	}
	// Explicit owner selection is the whitelist. Capture the existing node
	// identity so replacing a device under the same label cannot retarget it.
	root := node
	if p, _, ok := splitDeviceRoute(node); ok {
		root = p
	}
	identity, childIdentity := "", ""
	if root != "local" {
		n, e := m.store.Node(root)
		if e != nil {
			return PortPreview{}, e
		}
		identity = n.Identity
		if _, child, routed := splitDeviceRoute(node); routed {
			children, e := (Server{Store: m.store}).fetchGatewayChildren(ctx, n)
			if e != nil {
				return PortPreview{}, e
			}
			for _, v := range children {
				if v.Name == root+"/"+child {
					childIdentity = v.Identity
					break
				}
			}
			if childIdentity == "" {
				return PortPreview{}, engine.ErrNotFound
			}
		}
	}
	valid := func() bool {
		if root == "local" {
			return true
		}
		n, e := m.store.Node(root)
		return e == nil && n.Identity == identity
	}
	// Probe once before publishing a preview link.
	probe, cancelProbe := context.WithTimeout(ctx, 5*time.Second)
	c, e := openPinnedDevicePort(probe, m.store, node, port, identity, childIdentity)
	defer cancelProbe()
	if e != nil {
		return PortPreview{}, e
	}
	c.Close()
	token, e := m.store.AdminToken()
	if e != nil {
		return PortPreview{}, e
	}
	id, e := engine.Random(16)
	if e != nil {
		return PortPreview{}, e
	}
	ln, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		return PortPreview{}, e
	}
	expiry := time.Now().Add(previewTTL)
	pctx, cancel := context.WithCancel(context.Background())
	p := &previewSession{info: PortPreview{ID: id, Node: node, Port: port, ExpiresAt: expiry.UnixMilli()}, cancel: cancel, active: map[net.Conn]struct{}{}}
	// Cookie isolation is host based, NOT port based. Use a new reserved
	// loopback hostname for each preview; never share the console's IP host.
	host := net.JoinHostPort("mt-"+id+".localhost", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
	origin := "http://" + host
	entry := "/fwd/" + strconv.Itoa(port) + "/"
	key := sha256.Sum256([]byte(token))
	bootstrap, e := engine.Random(32)
	if e != nil {
		ln.Close()
		cancel()
		return PortPreview{}, e
	}
	p.entryKey = bootstrap
	p.entryURL = origin + entry
	session := previewMAC(key[:], "cookie", id, p.info.ExpiresAt)
	cookieName := previewCookiePrefix + id
	target := &url.URL{Scheme: "http", Host: portAddress(port)}
	tr := &http.Transport{MaxIdleConns: 8, MaxIdleConnsPerHost: 8, MaxConnsPerHost: 16, IdleConnTimeout: 20 * time.Second, ResponseHeaderTimeout: 15 * time.Second, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		if !valid() {
			return nil, engine.ErrDenied
		}
		dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return openPinnedDevicePort(dialCtx, m.store, node, port, identity, childIdentity)
	}}
	p.transport = tr
	proxy := &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = target.Host
			r.Out.Header.Del("Cookie")
			for _, c := range r.In.Cookies() {
				if !strings.HasPrefix(strings.ToLower(c.Name), previewCookiePrefix) {
					r.Out.AddCookie(c)
				}
			}
			if r.In.Header.Get("Origin") == origin {
				r.Out.Header.Set("Origin", target.String())
			}
			r.Out.Header.Del("Referer")
		},
		ModifyResponse: func(resp *http.Response) error {
			if loc, e := url.Parse(resp.Header.Get("Location")); e == nil && loc.IsAbs() && loc.Host == target.Host {
				loc.Scheme = "http"
				loc.Host = host
				resp.Header.Set("Location", loc.String())
			}
			cookies := resp.Cookies()
			resp.Header.Del("Set-Cookie")
			for _, c := range cookies {
				if strings.HasPrefix(strings.ToLower(c.Name), previewCookiePrefix) {
					continue
				}
				c.Domain = "" // do not let an app set cookies for sibling previews.
				resp.Header.Add("Set-Cookie", c.String())
			}
			resp.Header.Set("Referrer-Policy", "no-referrer")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, e error) {
			http.Error(w, "目标端口暂不可用", http.StatusBadGateway)
		},
	}
	p.server = &http.Server{ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 32 << 10, BaseContext: func(net.Listener) context.Context { return pctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			if r.Host != host || time.Now().After(expiry) || pctx.Err() != nil || !valid() {
				http.Error(w, "预览已关闭", 403)
				return
			}
			if r.Method == "GET" && r.URL.Path == entry && r.URL.Query().Has("key") {
				p.entryMu.Lock()
				ok := equalSecret(r.URL.Query().Get("key"), p.entryKey) && p.used.CompareAndSwap(false, true)
				p.entryMu.Unlock()
				if !ok {
					http.Error(w, "预览链接无效或已使用", 403)
					return
				}
				http.SetCookie(w, &http.Cookie{Name: cookieName, Value: session, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: expiry})
				http.Redirect(w, r, "/", http.StatusSeeOther)
				return
			}
			if o := r.Header.Get("Origin"); o != "" && o != origin {
				http.Error(w, "已拒绝跨源请求", 403)
				return
			}
			if r.Header.Get("Sec-Fetch-Site") == "cross-site" && !(r.Method == "GET" && r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document") {
				http.Error(w, "已拒绝跨站请求", 403)
				return
			}
			ck, e := r.Cookie(cookieName)
			if e != nil || !equalSecret(ck.Value, session) {
				http.Error(w, "需要主人授权预览", 403)
				return
			}
			proxy.ServeHTTP(w, r)
		}),
	}
	m.mu.Lock()
	if m.closed || len(m.rows) >= 16 {
		m.mu.Unlock()
		ln.Close()
		cancel()
		return PortPreview{}, engine.ErrCapacity
	}
	p.info.URL = origin + "/"
	m.rows[id] = p
	m.mu.Unlock()
	go func() { _ = p.server.Serve(&previewListener{Listener: ln, p: p}); m.stopOne(id) }()
	go func() {
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		timer := time.NewTimer(time.Until(expiry))
		defer timer.Stop()
		for {
			select {
			case <-pctx.Done():
				return
			case <-timer.C:
				m.stopOne(id)
				return
			case <-tick.C:
				if !valid() {
					m.stopOne(id)
					return
				}
				if childIdentity != "" {
					n, e := m.store.Node(root)
					if e != nil {
						m.stopOne(id)
						return
					}
					check, stop := context.WithTimeout(pctx, 2*time.Second)
					matched, e := previewChildMatches(check, m.store, n, node, childIdentity)
					stop()
					if e == nil && !matched {
						m.stopOne(id)
						return
					}
				}
			}
		}
	}()
	out := p.info
	out.URL = p.entryURL + "?key=" + bootstrap
	return out, nil
}

// An identity-only lookup avoids probing unrelated offline children on every
// preview sweep. Transport errors are not authoritative deletion notices.
func previewChildMatches(ctx context.Context, store *engine.Store, n engine.Node, route, expected string) (bool, error) {
	_, child, ok := splitDeviceRoute(route)
	if !ok {
		return false, engine.ErrDenied
	}
	base, tok, e := store.ResolvePinnedNodeEndpoint(n)
	if e != nil {
		return false, e
	}
	rem := NewRemote(base, tok)
	rem.HTTP = store.NodeHTTPClient(n, 2*time.Second)
	defer rem.HTTP.CloseIdleConnections()
	raw, e := rem.Request(ctx, http.MethodGet, "/api/v1/preview-child/"+url.PathEscape(child), nil)
	if e != nil {
		return false, e
	}
	var v struct {
		Identity string `json:"identity"`
	}
	if e = json.Unmarshal(raw, &v); e != nil {
		return false, e
	}
	return v.Identity == expected, nil
}

// Only an already authenticated owner can open a byte tunnel to a chosen
// loopback port. All browser traffic stays on the isolated preview listener.
func (s Server) registerPortForward(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/preview-child/{child}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin || p.Delegated {
			fail(w, engine.ErrDenied)
			return
		}
		n, e := s.Store.Node(r.PathValue("child"))
		if errors.Is(e, engine.ErrNotFound) {
			write(w, 200, map[string]string{"identity": ""})
			return
		}
		if e != nil {
			fail(w, e)
			return
		}
		write(w, 200, map[string]string{"identity": n.Identity})
	}))

	mux.HandleFunc("GET /api/v1/preview-stream/{port}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin || !strings.EqualFold(r.Header.Get("Upgrade"), previewUpgrade) {
			fail(w, engine.ErrDenied)
			return
		}
		port, e := strconv.Atoi(r.PathValue("port"))
		if e != nil || !validPreviewPort(port) {
			fail(w, errors.New("无效端口"))
			return
		}
		child := r.URL.Query().Get("node")
		if strings.Contains(child, "/") {
			fail(w, engine.ErrDenied)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		expected := r.URL.Query().Get("identity")
		if !isLocalNode(child) && expected == "" {
			cancel()
			fail(w, engine.ErrDenied)
			return
		}
		target, e := openPinnedDevicePort(ctx, s.Store, child, port, expected, "")
		cancel()
		if e != nil {
			fail(w, e)
			return
		}
		defer target.Close()
		hj, ok := w.(http.Hijacker)
		if !ok {
			fail(w, errors.New("传输不支持升级"))
			return
		}
		conn, rw, e := hj.Hijack()
		if e != nil {
			return
		}
		defer conn.Close()
		_, e = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + previewUpgrade + "\r\n\r\n")
		if e != nil || rw.Flush() != nil {
			return
		}
		done := make(chan struct{})
		if expected != "" {
			watchDone := make(chan struct{})
			defer close(watchDone)
			go func() {
				ticker := time.NewTicker(time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-watchDone:
						return
					case <-ticker.C:
						n, err := s.Store.Node(child)
						if err != nil || n.Identity != expected {
							target.Close()
							conn.Close()
							return
						}
					}
				}
			}()
		}
		go func() { _, _ = io.Copy(target, rw); target.Close(); close(done) }()
		_, _ = io.Copy(conn, target)
		conn.Close()
		target.Close()
		<-done
	}))
	if s.Previews == nil {
		return
	}
	mux.HandleFunc("GET /api/v1/port-previews", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		write(w, 200, s.Previews.List())
	}))
	mux.HandleFunc("POST /api/v1/port-previews", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var in struct {
			Node          string `json:"node"`
			Port          int    `json:"port"`
			OpenInBrowser bool   `json:"open_in_browser,omitempty"`
		}
		if e := decode(w, r, &in); e != nil {
			fail(w, e)
			return
		}
		v, e := s.Previews.Start(r.Context(), in.Node, in.Port)
		if e == nil && in.OpenInBrowser {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			opener := "xdg-open"
			if runtime.GOOS == "darwin" {
				opener = "/usr/bin/open"
			}
			v.Opened = exec.CommandContext(ctx, opener, v.URL).Run() == nil
			cancel()
		}
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/port-previews/{id}/reopen", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		v, e := s.Previews.Reopen(r.PathValue("id"))
		respond(w, v, e)
	}))
	mux.HandleFunc("DELETE /api/v1/port-previews/{id}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		if !s.Previews.stopOne(r.PathValue("id")) {
			fail(w, engine.ErrNotFound)
			return
		}
		write(w, 200, map[string]bool{"closed": true})
	}))
}

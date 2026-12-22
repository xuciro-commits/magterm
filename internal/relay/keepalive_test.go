package relay

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestControlWatchdogUnansweredPingAndSleepWakeJump(t *testing.T) {
	t.Run("half-open socket closed on pong timeout", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		// Drain writes silently without ever replying (simulates half-open blackhole).
		go func() { _, _ = io.Copy(io.Discard, serverConn) }()

		done := make(chan struct{})
		defer close(done)
		cfg := controlWatchdogConfig{
			pingInterval:    40 * time.Millisecond,
			pongTimeout:     60 * time.Millisecond,
			wakePongTimeout: 30 * time.Millisecond,
			checkInterval:   10 * time.Millisecond,
			wakeJump:        500 * time.Millisecond,
			wallNow:         func() time.Time { return time.Now().Round(0) },
		}
		wd := startControlWatchdog(ctx, done, clientConn, cfg, nil, func() error {
			_, err := clientConn.Write([]byte("ping\n"))
			return err
		}, nil)

		start := time.Now()
		var buf [16]byte
		_, err := clientConn.Read(buf[:])
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected watchdog to close unresponsive connection")
		}
		if !wd.FastReconnect() {
			t.Fatal("expected FastReconnect flag after pong timeout")
		}
		if elapsed > time.Second {
			t.Fatalf("watchdog took too long to close half-open socket: %s", elapsed)
		}
	})

	t.Run("wall-clock sleep-wake jump probes immediately and drops dead post-sleep socket", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		var blackhole atomic.Bool
		var pings atomic.Int32
		var wd *controlWatchdog

		var wallMu sync.Mutex
		var wallOffset time.Duration
		wallClock := func() time.Time {
			wallMu.Lock()
			off := wallOffset
			wallMu.Unlock()
			return time.Now().Round(0).Add(off)
		}

		done := make(chan struct{})
		defer close(done)
		cfg := controlWatchdogConfig{
			pingInterval:    10 * time.Second, // deliberately huge so only wake-jump fires
			pongTimeout:     5 * time.Second,
			wakePongTimeout: 50 * time.Millisecond,
			checkInterval:   15 * time.Millisecond,
			wakeJump:        2 * time.Second,
			wallNow:         wallClock,
		}

		go func() {
			sc := bufio.NewScanner(serverConn)
			for sc.Scan() {
				pings.Add(1)
				if !blackhole.Load() {
					_, _ = serverConn.Write([]byte("pong\n"))
				}
			}
		}()

		readClosed := make(chan struct{})
		wd = startControlWatchdog(ctx, done, clientConn, cfg, nil, func() error {
			_, err := clientConn.Write([]byte("ping\n"))
			return err
		}, nil)
		go func() {
			defer close(readClosed)
			sc := bufio.NewScanner(clientConn)
			for sc.Scan() {
				wd.TouchInbound()
			}
		}()

		// 1. Simulate wake from 30s sleep while socket is still alive: must survive!
		time.Sleep(25 * time.Millisecond)
		wallMu.Lock()
		wallOffset += 30 * time.Second
		wallMu.Unlock()
		waitWarmFixture(t, "urgent wake ping answered", func() bool { return pings.Load() >= 1 })
		time.Sleep(80 * time.Millisecond)
		select {
		case <-readClosed:
			t.Fatal("healthy connection closed after answered wake ping")
		default:
		}

		// 2. Simulate wake from another 45s sleep where NAT dropped the socket silently: must close fast!
		blackhole.Store(true)
		wakeStart := time.Now()
		wallMu.Lock()
		wallOffset += 45 * time.Second
		wallMu.Unlock()
		select {
		case <-readClosed:
		case <-time.After(time.Second):
			t.Fatal("dead post-sleep socket was not closed within wakePongTimeout")
		}
		if !wd.FastReconnect() || time.Since(wakeStart) > time.Second {
			t.Fatalf("expected fast reconnect after post-sleep drop, elapsed=%s", time.Since(wakeStart))
		}
	})
}

func TestMCPIngressZombieEvictionAndClosedWarmStreamFallback(t *testing.T) {
	h := NewHubWithCapacity(16)
	managed, err := OpenManagedTLS(filepath.Join(t.TempDir(), "relay-tls"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h.HTTPHandler("zombie-warm-test"))
	srv.Listener = tls.NewListener(srv.Listener, managed.Config())
	srv.Start()
	srv.URL = strings.Replace(srv.URL, "http:", "https:", 1)
	defer srv.Close()
	addr := srv.URL + "#" + managed.Pin()

	key, err := LoadOrCreateFabricKey("")
	if err != nil {
		t.Fatal(err)
	}
	ingressID := MCPIngressID(key.PubHex)

	// 1. Open a raw authenticated control connection that stops responding (zombie before reconnect).
	zCtx, zCancel := context.WithTimeout(context.Background(), 5*time.Second)
	hdrs := DualControllerHeaders(key, "mcp-ingress", "", "")
	zombieConn, err := dialUpgradeWithHeaders(zCtx, addr, "/v2/mcp-ingress", "magterm-mcp-ingress", hdrs)
	zCancel()
	if err != nil {
		t.Fatal(err)
	}
	defer zombieConn.Close()
	zScan := bufio.NewScanner(zombieConn)
	if !zScan.Scan() {
		t.Fatal("zombie handshake failed")
	}
	zombieClosed := make(chan struct{})
	go func() {
		defer close(zombieClosed)
		var b [16]byte
		for {
			if _, err := zombieConn.Read(b[:]); err != nil {
				return
			}
		}
	}()

	// 2. Start the real reconnected client with the same FabricKey: server must evict zombie immediately.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var postCount atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postCount.Add(1)
		_, _ = io.WriteString(w, "LIVE_OK")
	})
	go RunMCPIngressClient(ctx, addr, key, handler, nil)

	select {
	case <-zombieClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("reconnected controller did not evict superseded zombie control socket")
	}
	waitWarmFixture(t, "two warm slots ready", func() bool { return h.mcpWarmReady.Load() == 2 })

	// 3. Inject a peer-closed TLS stream directly into the active entry's warm slot
	// (simulating a warm reverse stream whose client side expired/closed just before handoff)
	// and verify POST seamlessly discards it without 502 or duplicate execution.
	sCtx, sCancel := context.WithTimeout(ctx, 3*time.Second)
	sid := "mcps_closed_warm_fixture"
	pending := &pendingMCPStream{conn: make(chan net.Conn, 1), done: make(chan struct{})}
	h.mu.Lock()
	h.ensureMCP()
	h.mcpStreams[sid] = pending
	active := h.mcpIngresses[ingressID][0]
	h.mu.Unlock()
	clientWarmConn, err := dialUpgradeWithHeaders(sCtx, addr, "/v2/mcp-stream", "magterm-mcp-stream", map[string]string{"X-Magterm-Stream": sid})
	sCancel()
	if err != nil {
		t.Fatal(err)
	}
	serverSideDeadWarm := <-pending.conn
	close(pending.done)
	// Close the client side so TLS close_notify + TCP FIN arrive on serverSideDeadWarm.
	_ = clientWarmConn.Close()
	time.Sleep(30 * time.Millisecond)
	if !isIdleStreamClosed(serverSideDeadWarm) {
		_ = serverSideDeadWarm.Close()
		t.Fatalf("expected isIdleStreamClosed to detect peer-closed idle TLS stream (type=%T)", serverSideDeadWarm)
	}

	// Drain existing warm slots and feed the dead warm stream first, followed by normal refill.
	fedDead := make(chan struct{})
	go func() {
		active.warm <- serverSideDeadWarm
		close(fedDead)
	}()
	// Ensure our dead stream is the one pulled by acquireMCPStream if not already satisfied.
	hc := &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	defer hc.CloseIdleConnections()
	for i := 0; i < 4; i++ {
		resp, err := hc.Post(srv.URL+"/m/"+ingressID+"/api/check", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != "LIVE_OK" {
			t.Fatalf("request %d failed when closed warm stream was present: HTTP %d %q", i, resp.StatusCode, string(body))
		}
	}
	select {
	case <-fedDead:
	case <-time.After(2 * time.Second):
		_ = serverSideDeadWarm.Close()
	}
	if got := postCount.Load(); got != 4 {
		t.Fatalf("expected exactly 4 single-execution POSTs without retry duplication, got %d", got)
	}
}

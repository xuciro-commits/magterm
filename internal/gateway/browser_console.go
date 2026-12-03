package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const DefaultBrowserConsoleAddr = "127.0.0.1:18782"

type BrowserConsoleStatus struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url"`
}

// BrowserConsole owns only the optional browser listener. The native desktop,
// CLI and MCP all keep using the primary gateway, even when this is disabled.
type BrowserConsole struct {
	mu       sync.Mutex
	addr     string
	server   *http.Server
	listener net.Listener
	handler  http.Handler
}

type browserRequestKey struct{}

func NewBrowserConsole(addr string) *BrowserConsole {
	return &BrowserConsole{addr: addr}
}

func (b *BrowserConsole) Bind(handler http.Handler) { b.handler = handler }

func (b *BrowserConsole) Status() BrowserConsoleStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.statusLocked()
}

func (b *BrowserConsole) statusLocked() BrowserConsoleStatus {
	if b.listener == nil {
		return BrowserConsoleStatus{}
	}
	return BrowserConsoleStatus{Enabled: true, URL: "http://" + b.listener.Addr().String()}
}

func (b *BrowserConsole) SetEnabled(enabled bool) (BrowserConsoleStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if enabled {
		if b.listener != nil {
			return b.statusLocked(), nil
		}
		host, _, err := net.SplitHostPort(b.addr)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || !ip.IsLoopback() {
			return BrowserConsoleStatus{}, errors.New("Web 控制台仅允许本机回环地址")
		}
		if b.handler == nil {
			return BrowserConsoleStatus{}, errors.New("Web 控制台尚未初始化")
		}
		ln, err := net.Listen("tcp", b.addr)
		if err != nil {
			return BrowserConsoleStatus{}, err
		}
		srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 2 * time.Minute, WriteTimeout: 2 * time.Minute, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 32 << 10}
		srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b.mu.Lock()
			active := b.server == srv
			b.mu.Unlock()
			if !active {
				http.Error(w, "Web 控制台已关闭", http.StatusServiceUnavailable)
				return
			}
			// The browser listener is not an additional MCP ingress.
			if r.URL.Path == "/mcp" || r.URL.Path == "/mcp/" {
				http.NotFound(w, r)
				return
			}
			b.handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), browserRequestKey{}, true)))
		})
		b.listener, b.server = ln, srv
		go func() {
			_ = srv.Serve(ln)
			b.mu.Lock()
			if b.server == srv {
				b.server, b.listener = nil, nil
			}
			b.mu.Unlock()
		}()
	} else if b.server != nil {
		srv, ln := b.server, b.listener
		b.server, b.listener = nil, nil
		// Stop accepting immediately; give the switch request time to respond.
		_ = ln.Close()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if srv.Shutdown(ctx) != nil {
				_ = srv.Close()
			}
		}()
	}
	return b.statusLocked(), nil
}

func browserAsset(path string) bool {
	return path == "/" || path == "/m" || strings.HasPrefix(path, "/m/") || path == "/index.html" || path == "/style.css" || path == "/app.js" || path == "/kernel.js" || strings.HasPrefix(path, "/modules/") || path == "/favicon.svg" || len(path) >= 7 && path[:7] == "/icons/" || len(path) >= 9 && path[:9] == "/plugins/"
}

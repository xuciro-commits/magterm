package relay

import (
	"bufio"
	"net"
	"net/http"
	"sync"
	"time"
)

const DefaultConnectionLimit = 1024

type trackedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *trackedConn) Close() error { e := c.Conn.Close(); c.once.Do(c.release); return e }

type trackedUpgrade struct {
	http.ResponseWriter
	release  func()
	hijacked bool
}

func (w *trackedUpgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, e := w.ResponseWriter.(http.Hijacker).Hijack()
	if e != nil {
		return nil, nil, e
	}
	w.hijacked = true
	return &trackedConn{Conn: c, release: w.release}, rw, nil
}
func (h *Hub) limitUpgrades(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/agent", "/v2/bridge", "/v2/mcp-ingress", "/v2/mcp-stream":
		default:
			next.ServeHTTP(w, r)
			return
		}
		if _, ok := w.(http.Hijacker); !ok {
			http.Error(w, "upgrade unavailable", http.StatusInternalServerError)
			return
		}
		select {
		case h.connections <- struct{}{}:
		default:
			http.Error(w, "relay capacity reached", http.StatusServiceUnavailable)
			return
		}
		tw := &trackedUpgrade{ResponseWriter: w, release: func() { <-h.connections }}
		defer func() {
			if !tw.hijacked {
				tw.release()
			}
		}()
		next.ServeHTTP(tw, r)
	})
}
func (h *Hub) ConnectionCount() int     { return len(h.connections) }
func setBridgeReadDeadline(c net.Conn)  { _ = c.SetReadDeadline(time.Now().Add(2 * time.Minute)) }
func setBridgeWriteDeadline(c net.Conn) { _ = c.SetWriteDeadline(time.Now().Add(15 * time.Second)) }

package testfixture

import (
	"context"
	"net"
	"net/http"
	"sync"
)

// MemoryHTTP is an HTTP transport fixture backed only by net.Pipe. No socket
// listener, real terminal, shell, or system permissions are needed.
type MemoryHTTP struct {
	listener *pipeListener
	server   *http.Server
	done     chan struct{}
}

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}
type pipeAddress struct{}

func (pipeAddress) Network() string    { return "memory" }
func (pipeAddress) String() string     { return "memory-http" }
func (l *pipeListener) Addr() net.Addr { return pipeAddress{} }
func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error { l.once.Do(func() { close(l.closed) }); return nil }

func NewMemoryHTTP(h http.Handler) *MemoryHTTP {
	m := &MemoryHTTP{listener: &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}, server: &http.Server{Handler: h}, done: make(chan struct{})}
	go func() { defer close(m.done); _ = m.server.Serve(m.listener) }()
	return m
}
func (m *MemoryHTTP) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	a, b := net.Pipe()
	select {
	case m.listener.conns <- b:
		return a, nil
	case <-ctx.Done():
		a.Close()
		b.Close()
		return nil, ctx.Err()
	case <-m.listener.closed:
		a.Close()
		b.Close()
		return nil, net.ErrClosed
	}
}
func (m *MemoryHTTP) Close() {
	_ = m.listener.Close()
	<-m.done
	_ = m.server.Close()
}

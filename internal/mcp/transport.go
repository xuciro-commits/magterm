package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"magterm/internal/mcp/jsonrpc"
)

const maxWireBytes = 16 << 20

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonrpc.Error  `json:"error,omitempty"`
}

func (m rpcMessage) isRequest() bool {
	return m.Method != "" && len(m.ID) > 0 && string(m.ID) != "null"
}
func (m rpcMessage) isNotification() bool {
	return m.Method != "" && (len(m.ID) == 0 || string(m.ID) == "null")
}
func (m rpcMessage) isResponse() bool { return m.Method == "" && len(m.ID) > 0 }

type Connection interface {
	Read(ctx context.Context) (rpcMessage, error)
	Write(ctx context.Context, msg rpcMessage) error
	Close() error
}

type Transport interface {
	Connect(ctx context.Context) (Connection, error)
}

type ioConn struct {
	r       *bufio.Reader
	w       io.Writer
	wmu     sync.Mutex
	closeFn func() error
	once    sync.Once
	closeCh chan struct{}
	msgCh   chan readItem
}

type readItem struct {
	msg rpcMessage
	err error
}

func newIOConn(r io.Reader, w io.Writer, closeFn func() error) *ioConn {
	c := &ioConn{
		r:       bufio.NewReaderSize(r, 16<<10),
		w:       w,
		closeFn: closeFn,
		closeCh: make(chan struct{}),
		msgCh:   make(chan readItem, 16),
	}
	go c.readLoop()
	return c
}

func (c *ioConn) readLoop() {
	defer close(c.msgCh)
	var lineBuf bytes.Buffer
	for {
		chunk, isPrefix, err := c.r.ReadLine()
		if len(chunk) > 0 {
			if lineBuf.Len()+len(chunk) > maxWireBytes {
				c.msgCh <- readItem{err: errors.New("MCP message exceeds 16 MiB limit")}
				return
			}
			lineBuf.Write(chunk)
		}
		if isPrefix {
			continue
		}
		if lineBuf.Len() > 0 {
			raw := bytes.TrimSpace(lineBuf.Bytes())
			if len(raw) > 0 {
				var msg rpcMessage
				if uerr := json.Unmarshal(raw, &msg); uerr != nil {
					c.msgCh <- readItem{err: uerr}
					return
				}
				select {
				case c.msgCh <- readItem{msg: msg}:
				case <-c.closeCh:
					return
				}
			}
			lineBuf.Reset()
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				select {
				case c.msgCh <- readItem{err: err}:
				case <-c.closeCh:
				}
			}
			return
		}
	}
}

func (c *ioConn) Read(ctx context.Context) (rpcMessage, error) {
	select {
	case <-ctx.Done():
		return rpcMessage{}, ctx.Err()
	case <-c.closeCh:
		return rpcMessage{}, io.EOF
	case item, ok := <-c.msgCh:
		if !ok {
			return rpcMessage{}, io.EOF
		}
		if item.err != nil {
			return rpcMessage{}, item.err
		}
		return item.msg, nil
	}
}

func (c *ioConn) Write(ctx context.Context, msg rpcMessage) error {
	msg.JSONRPC = "2.0"
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// CommandTransport uses an os.File pipe, which supports write deadlines.
	// Closing/expiring a blocked request must not pin the downstream lease.
	if f, ok := c.w.(*os.File); ok {
		if deadline, ok := ctx.Deadline(); ok {
			_ = f.SetWriteDeadline(deadline)
		}
		stopped := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { _ = f.SetWriteDeadline(time.Now()); close(stopped) })
		defer func() {
			if !stop() {
				<-stopped
			}
			_ = f.SetWriteDeadline(time.Time{})
		}()
	}
	_, err = c.w.Write(b)
	return err
}

func (c *ioConn) Close() error {
	var err error
	c.once.Do(func() {
		close(c.closeCh)
		if c.closeFn != nil {
			err = c.closeFn()
		}
	})
	return err
}

type StdioTransport struct{}

func (*StdioTransport) Connect(_ context.Context) (Connection, error) {
	return newIOConn(os.Stdin, os.Stdout, nil), nil
}

type CommandTransport struct {
	Command           *exec.Cmd
	TerminateDuration time.Duration
}

func (t *CommandTransport) Connect(_ context.Context) (Connection, error) {
	if t.Command == nil {
		return nil, errors.New("nil command")
	}
	stdin, err := t.Command.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := t.Command.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	dur := t.TerminateDuration
	if dur <= 0 {
		dur = time.Second
	}
	// A nil stderr is connected directly to the null device by os/exec.
	// Using io.Discard instead creates a copying pipe which may remain open
	// in a descendant even after the MCP process has been terminated.
	// Bound Wait's pipe cleanup for explicitly configured stderr writers too.
	if t.Command.WaitDelay <= 0 || t.Command.WaitDelay > dur {
		t.Command.WaitDelay = dur
	}
	if err := t.Command.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- t.Command.Wait() }()
	return newIOConn(stdout, stdin, func() error {
		_ = stdin.Close()
		_ = stdout.Close()
		select {
		case err := <-waitCh:
			return err
		case <-time.After(dur):
		}
		if t.Command.Process != nil {
			_ = t.Command.Process.Signal(syscall.SIGTERM)
			select {
			case err := <-waitCh:
				return err
			case <-time.After(dur):
				_ = t.Command.Process.Kill()
				return <-waitCh
			}
		}
		return nil
	}), nil
}

type memTransport struct{ conn *memConn }

type memConn struct {
	in      <-chan rpcMessage
	out     chan<- rpcMessage
	closed  chan struct{}
	closeMu sync.Once
}

func NewInMemoryTransports() (Transport, Transport) {
	ab := make(chan rpcMessage, 32)
	ba := make(chan rpcMessage, 32)
	closed := make(chan struct{})
	var once sync.Once
	closeFn := func() { once.Do(func() { close(closed) }) }
	a := &memConn{in: ba, out: ab, closed: closed}
	b := &memConn{in: ab, out: ba, closed: closed}
	_ = closeFn
	return &memTransport{conn: a}, &memTransport{conn: b}
}

func (t *memTransport) Connect(_ context.Context) (Connection, error) { return t.conn, nil }

func (c *memConn) Read(ctx context.Context) (rpcMessage, error) {
	select {
	case <-ctx.Done():
		return rpcMessage{}, ctx.Err()
	case <-c.closed:
		return rpcMessage{}, io.EOF
	case m, ok := <-c.in:
		if !ok {
			return rpcMessage{}, io.EOF
		}
		return m, nil
	}
}

func (c *memConn) Write(ctx context.Context, msg rpcMessage) error {
	msg.JSONRPC = "2.0"
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	var clone rpcMessage
	if err := json.Unmarshal(b, &clone); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		return io.ErrClosedPipe
	case c.out <- clone:
		return nil
	}
}

func (c *memConn) Close() error {
	c.closeMu.Do(func() {
		defer func() { _ = recover() }()
		close(c.closed)
	})
	return nil
}

type StreamableClientTransport struct {
	Endpoint             string
	HTTPClient           *http.Client
	MaxRetries           int
	DisableStandaloneSSE bool
}

type httpClientConn struct {
	endpoint  string
	client    *http.Client
	mu        sync.Mutex
	sessionID string
	in        chan readItem
	closed    chan struct{}
	once      sync.Once
}

func (t *StreamableClientTransport) Connect(_ context.Context) (Connection, error) {
	if t.Endpoint == "" {
		return nil, errors.New("empty MCP HTTP endpoint")
	}
	cl := t.HTTPClient
	if cl == nil {
		cl = http.DefaultClient
	}
	return &httpClientConn{
		endpoint: t.Endpoint,
		client:   cl,
		in:       make(chan readItem, 32),
		closed:   make(chan struct{}),
	}, nil
}

func (c *httpClientConn) Read(ctx context.Context) (rpcMessage, error) {
	select {
	case <-ctx.Done():
		return rpcMessage{}, ctx.Err()
	case <-c.closed:
		return rpcMessage{}, io.EOF
	case item := <-c.in:
		return item.msg, item.err
	}
}

func (c *httpClientConn) Write(ctx context.Context, msg rpcMessage) error {
	msg.JSONRPC = "2.0"
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if newSID := resp.Header.Get("Mcp-Session-Id"); newSID != "" {
		c.mu.Lock()
		c.sessionID = newSID
		c.mu.Unlock()
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("MCP HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	ct := resp.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "text/event-stream") {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 16<<10), maxWireBytes)
		var dataLines []string
		flushEvent := func() error {
			if len(dataLines) == 0 {
				return nil
			}
			payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
			dataLines = dataLines[:0]
			if payload == "" {
				return nil
			}
			return c.pushPayload([]byte(payload))
		}
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if err := flushEvent(); err != nil {
					return err
				}
				continue
			}
			if after, ok := strings.CutPrefix(line, "data:"); ok {
				dataLines = append(dataLines, strings.TrimPrefix(after, " "))
			}
		}
		if err := sc.Err(); err != nil {
			return err
		}
		return flushEvent()
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxWireBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxWireBytes {
		return errors.New("MCP HTTP response exceeds 16 MiB")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return c.pushPayload(raw)
}

func (c *httpClientConn) pushPayload(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '[' {
		var batch []rpcMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return err
		}
		for _, m := range batch {
			select {
			case c.in <- readItem{msg: m}:
			case <-c.closed:
				return io.ErrClosedPipe
			}
		}
		return nil
	}
	var m rpcMessage
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return err
	}
	select {
	case c.in <- readItem{msg: m}:
		return nil
	case <-c.closed:
		return io.ErrClosedPipe
	}
}

func (c *httpClientConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

type StreamableHTTPOptions struct {
	Stateless           bool
	JSONResponse        bool
	MaxRequestBodyBytes int64
	MintSessionID       func(*http.Request) string
}

func NewStreamableHTTPHandler(getServer func(*http.Request) *Server, opts *StreamableHTTPOptions) http.Handler {
	maxBytes := int64(4 << 20)
	if opts != nil && opts.MaxRequestBodyBytes > 0 {
		maxBytes = opts.MaxRequestBodyBytes
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		srv := getServer(r)
		if srv == nil {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
		if err != nil {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		if int64(len(raw)) > maxBytes {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		ss := &ServerSession{server: srv}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			http.Error(w, "Empty JSON-RPC body", http.StatusBadRequest)
			return
		}
		if trimmed[0] == '[' {
			var batch []rpcMessage
			if err := json.Unmarshal(trimmed, &batch); err != nil || len(batch) == 0 {
				writeJSONRPC(w, http.StatusBadRequest, rpcMessage{JSONRPC: "2.0", Error: &jsonrpc.Error{Code: jsonrpc.CodeParseError, Message: "invalid JSON-RPC batch"}})
				return
			}
			var replies []rpcMessage
			for _, msg := range batch {
				if msg.isNotification() {
					srv.handleNotification(r.Context(), ss, msg)
					continue
				}
				if msg.isRequest() {
					replies = append(replies, srv.handleRequest(r.Context(), ss, msg))
				}
			}
			if len(replies) == 0 {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(replies)
			return
		}
		var msg rpcMessage
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			writeJSONRPC(w, http.StatusBadRequest, rpcMessage{JSONRPC: "2.0", Error: &jsonrpc.Error{Code: jsonrpc.CodeParseError, Message: "invalid JSON-RPC message"}})
			return
		}
		if msg.isNotification() {
			srv.handleNotification(r.Context(), ss, msg)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if !msg.isRequest() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if msg.Method == "initialize" && opts != nil && opts.MintSessionID != nil && strings.TrimSpace(r.Header.Get("Mcp-Session-Id")) == "" {
			if sid := opts.MintSessionID(r); sid != "" {
				w.Header().Set("Mcp-Session-Id", sid)
			}
		}
		reply := srv.handleRequest(r.Context(), ss, msg)
		writeJSONRPC(w, http.StatusOK, reply)
	})
}

func writeJSONRPC(w http.ResponseWriter, status int, msg rpcMessage) {
	msg.JSONRPC = "2.0"
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(msg)
}

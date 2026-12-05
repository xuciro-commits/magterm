package gateway

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"magterm/internal/engine"
)

func readCodexClientFrame(r *bufio.Reader) ([]byte, error) {
	var h [2]byte
	if _, e := io.ReadFull(r, h[:]); e != nil {
		return nil, e
	}
	if h[0] != 0x81 || h[1]&0x80 == 0 {
		return nil, fmt.Errorf("unexpected client frame %x", h)
	}
	n := uint64(h[1] & 0x7f)
	if n == 126 {
		var b [2]byte
		if _, e := io.ReadFull(r, b[:]); e != nil {
			return nil, e
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	}
	if n == 127 {
		var b [8]byte
		if _, e := io.ReadFull(r, b[:]); e != nil {
			return nil, e
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	if n > codexMaxWireMessage {
		return nil, fmt.Errorf("oversize")
	}
	var mask [4]byte
	if _, e := io.ReadFull(r, mask[:]); e != nil {
		return nil, e
	}
	p := make([]byte, int(n))
	if _, e := io.ReadFull(r, p); e != nil {
		return nil, e
	}
	for i := range p {
		p[i] ^= mask[i%4]
	}
	return p, nil
}
func sendCodexServerFrame(w io.Writer, v any) error {
	p, e := json.Marshal(v)
	if e != nil {
		return e
	}
	h := []byte{0x81, byte(len(p))}
	if len(p) >= 126 {
		h = []byte{0x81, 126, byte(len(p) >> 8), byte(len(p))}
	}
	if _, e = w.Write(h); e != nil {
		return e
	}
	_, e = w.Write(p)
	return e
}
func TestCodexSocketSharedWakeInterrupt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix control socket fixture")
	}
	st, _ := openCollabTestEnv(t)
	dir, err := os.MkdirTemp("/tmp", "mtws-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "c.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	thread := "66666666-abcd-1234-abcd-123456789abc"
	turn := "accepted-turn"
	interrupt := make(chan bool, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, rw, e := w.(http.Hijacker).Hijack()
		if e != nil {
			return
		}
		defer c.Close()
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:]))
		if rw.Flush() != nil {
			return
		}
		for {
			p, e := readCodexClientFrame(rw.Reader)
			if e != nil {
				return
			}
			var req struct {
				ID     *int64         `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(p, &req) != nil {
				return
			}
			if req.ID == nil {
				continue
			}
			result := map[string]any{}
			switch req.Method {
			case "initialize":
				result["userAgent"] = "fixture"
			case "thread/read":
				result["thread"] = map[string]any{"id": thread, "cwd": "/fixture", "status": map[string]any{"type": "idle"}}
			case "thread/resume":
				result["thread"] = map[string]any{"id": thread}
			case "turn/start":
				result["turn"] = map[string]any{"id": turn}
			case "turn/interrupt":
				interrupt <- (req.Params["threadId"] == thread && req.Params["turnId"] == turn)
				// Completion before RPC response must not be lost.
				if sendCodexServerFrame(c, map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": thread, "turn": map[string]any{"id": turn, "status": "interrupted"}}}) != nil {
					return
				}
			default:
				return
			}
			if sendCodexServerFrame(c, map[string]any{"id": req.ID, "result": result}) != nil {
				return
			}
		}
	})}
	defer server.Close()
	go func() { _ = server.Serve(l) }()
	a := NewCodexCLIAdapter(st, "")
	a.SharedHost = true
	a.SocketPath = sock
	defer a.Close()
	if !a.Available() {
		t.Fatal("socket unavailable")
	}
	target := engine.CollabResumeTarget{Kind: "codex-cli", Locator: thread, Cwd: "/fixture", Worker: "fixture#1"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err = a.Verify(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err = a.Resume(ctx, target, "fixture"); err != nil {
		t.Fatal(err)
	}
	if _, err = ControlHumanGate(st, "stop"); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-interrupt:
		if !ok {
			t.Fatal("interrupt targeted wrong turn")
		}
	case <-ctx.Done():
		t.Fatal("interrupt not sent")
	}
	a.Close()
	if a.hasActiveTurn(thread) {
		t.Fatal("active turn left")
	}
	if !a.Available() {
		t.Fatal("shared host was stopped")
	}
}
func TestCodexSocketMissingHostCapability(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	a := NewCodexCLIAdapter(st, "codex")
	a.SharedHost = true
	a.SocketPath = filepath.Join(t.TempDir(), "missing.sock")
	st.RegisterCollabResumeAdapter("codex-cli", a)
	for _, c := range st.CollabHostCapabilities() {
		if c.HostKind == "codex-cli" {
			if !c.AdapterRegistered || c.Mode != "manual_notified" {
				t.Fatal(c)
			}
			return
		}
	}
	t.Fatal("missing capability")
}

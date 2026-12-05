package gateway

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The local Codex control socket is HTTP Upgrade + WebSocket, not JSONL.
// Only local Unix sockets are supported; no remote URL or listener is opened.
// Keep the small wire adapter separate from the JSON-RPC state machine.
const codexMaxWireMessage = 4 << 20

type codexSocket struct {
	conn    net.Conn
	reader  *bufio.Reader
	writeMu sync.Mutex
}

func defaultCodexSocket() (string, error) {
	root := os.Getenv("CODEX_HOME")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(home, ".codex")
	}
	return filepath.Join(root, "app-server-control", "app-server-control.sock"), nil
}
func dialCodexSocket(ctx context.Context, path string) (*codexSocket, error) {
	if path == "" {
		return nil, errors.New("codex control socket is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = c.Close()
		}
	}()
	deadline, _ := ctx.Deadline()
	_ = c.SetDeadline(deadline)
	nonce := make([]byte, 16)
	if _, err = rand.Read(nonce); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(nonce)
	req := fmt.Sprintf("GET / HTTP/1.1\r\nHost: localhost\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n\r\n", key)
	if _, err = io.WriteString(c, req); err != nil {
		return nil, err
	}
	r := bufio.NewReader(c)
	response, err := http.ReadResponse(r, &http.Request{Method: "GET"})
	if err != nil {
		return nil, err
	}
	expected := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if response.StatusCode != 101 || !strings.EqualFold(response.Header.Get("Upgrade"), "websocket") || response.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(expected[:]) || response.Header.Get("Sec-WebSocket-Extensions") != "" {
		return nil, errors.New("codex control socket websocket upgrade rejected")
	}
	_ = c.SetDeadline(time.Time{})
	ok = true
	return &codexSocket{conn: c, reader: r}, nil
}
func (s *codexSocket) close() { _ = s.conn.Close() }
func (s *codexSocket) writeFrame(op byte, p []byte) error {
	if len(p) > codexMaxWireMessage || (op >= 8 && len(p) > 125) {
		return errors.New("codex websocket frame too large")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var head [14]byte
	head[0] = 0x80 | op
	n := 2
	switch {
	case len(p) < 126:
		head[1] = 0x80 | byte(len(p))
	case len(p) <= 65535:
		head[1] = 0x80 | 126
		binary.BigEndian.PutUint16(head[2:4], uint16(len(p)))
		n = 4
	default:
		head[1] = 0x80 | 127
		binary.BigEndian.PutUint64(head[2:10], uint64(len(p)))
		n = 10
	}
	mask := head[n : n+4]
	if _, err := rand.Read(mask); err != nil {
		return err
	}
	data := make([]byte, len(p))
	for i, b := range p {
		data[i] = b ^ mask[i%4]
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	defer s.conn.SetWriteDeadline(time.Time{})
	_, err := s.conn.Write(head[:n+4])
	if err != nil {
		return err
	}
	_, err = s.conn.Write(data)
	return err
}
func (s *codexSocket) readMessage() ([]byte, error) {
	var message []byte
	fragmented := false
	for {
		var h [2]byte
		if _, err := io.ReadFull(s.reader, h[:]); err != nil {
			return nil, err
		}
		fin := h[0]&0x80 != 0
		op := h[0] & 0x0f
		if h[0]&0x70 != 0 || h[1]&0x80 != 0 {
			return nil, errors.New("invalid codex websocket frame flags")
		}
		n := uint64(h[1] & 0x7f)
		if n == 126 {
			var b [2]byte
			if _, err := io.ReadFull(s.reader, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		}
		if n == 127 {
			var b [8]byte
			if _, err := io.ReadFull(s.reader, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > codexMaxWireMessage || uint64(len(message))+n > codexMaxWireMessage {
			return nil, errors.New("codex websocket message exceeds limit")
		}
		if op >= 8 && (!fin || n > 125) {
			return nil, errors.New("invalid codex websocket control frame")
		}
		p := make([]byte, int(n))
		if _, err := io.ReadFull(s.reader, p); err != nil {
			return nil, err
		}
		switch op {
		case 8:
			return nil, io.EOF
		case 9:
			if err := s.writeFrame(10, p); err != nil {
				return nil, err
			}
			continue
		case 10:
			continue
		case 1:
			if fragmented {
				return nil, errors.New("unexpected codex websocket text frame")
			}
			message = p
		case 0:
			if !fragmented {
				return nil, errors.New("unexpected codex websocket continuation")
			}
			message = append(message, p...)
		default:
			return nil, errors.New("unsupported codex websocket frame")
		}
		if fin {
			return message, nil
		}
		fragmented = true
	}
}

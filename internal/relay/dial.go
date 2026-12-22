package relay

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func sha256Sum(b []byte) [32]byte {
	return sha256.Sum256(b)
}

func normalizeHTTPURL(raw string) string {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	if strings.HasPrefix(s, "wss://") {
		return "https://" + strings.TrimPrefix(s, "wss://")
	}
	if strings.HasPrefix(s, "ws://") {
		return "http://" + strings.TrimPrefix(s, "ws://")
	}
	if !strings.Contains(s, "://") && s != "" {
		return "http://" + s
	}
	return s
}

func dialUpgradeWithHeaders(ctx context.Context, relayURL, subPath, upgradeProto string, headers map[string]string) (net.Conn, error) {
	u, pin, err := ParseAddress(normalizeHTTPURL(relayURL))
	if err != nil {
		return nil, fmt.Errorf("parse relay url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	useTLS := scheme == "https" || scheme == "wss"
	host := u.Host
	if u.Port() == "" {
		if useTLS {
			host = net.JoinHostPort(u.Hostname(), "443")
		} else {
			host = net.JoinHostPort(u.Hostname(), "80")
		}
	}

	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     15 * time.Second,
			Interval: 5 * time.Second,
			Count:    3,
		},
	}
	var rawConn net.Conn
	if useTLS {
		d := &tls.Dialer{
			NetDialer: dialer,
			Config:    outerTLSConfig(u.Hostname(), pin),
		}
		rawConn, err = d.DialContext(ctx, "tcp", host)
	} else {
		rawConn, err = dialer.DialContext(ctx, "tcp", host)
	}
	if err != nil {
		return nil, err
	}

	stop := context.AfterFunc(ctx, func() { rawConn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = rawConn.SetDeadline(deadline)
	}
	path := strings.TrimRight(u.Path, "/") + subPath
	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: %s\r\nConnection: Upgrade\r\n", path, u.Host, upgradeProto)
	for k, v := range headers {
		fmt.Fprintf(&b, "%s: %s\r\n", k, strings.TrimSpace(v))
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(rawConn, b.String()); err != nil {
		_ = rawConn.Close()
		return nil, err
	}

	br := bufio.NewReader(rawConn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		_ = resp.Body.Close()
		_ = rawConn.Close()
		return nil, fmt.Errorf("relay upgrade rejected: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}
	_ = rawConn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: rawConn, r: br}, nil
	}
	return rawConn, nil
}

func DialRendezvous(ctx context.Context, relayURL, sessionID, role string) (net.Conn, error) {
	return dialUpgradeWithHeaders(ctx, relayURL, "/v1/rendezvous", "magpiper-relay", map[string]string{
		"X-Magterm-Session":  sessionID,
		"X-Magterm-Role":     role,
		"X-Magpiper-Session": sessionID,
		"X-Magpiper-Role":    role,
	})
}

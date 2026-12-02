package relay

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Candidates are hints, not authority. The endpoint's existing pinned TLS
// identity signs the address list and authenticates every winning connection.
type Candidates struct {
	Addresses []string `json:"addresses"`
	Cert      string   `json:"cert"`
	Signature string   `json:"signature"`
}

const DirectHeadStart = 150 * time.Millisecond
const maxCandidates = 16

func candidatePayload(node string, addresses []string) []byte {
	return []byte("mt-direct-v1\n" + node + "\n" + strings.Join(addresses, "\n"))
}

func validCandidate(s string) bool {
	a, err := netip.ParseAddrPort(s)
	if err != nil || a.Port() == 0 {
		return false
	}
	ip := a.Addr().Unmap()
	return ip.Is4() && (ip.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip))
}

func signedCandidates(node string, id Identity, port int) *Candidates {
	addrs, _ := net.InterfaceAddrs()
	var addresses []string
	for _, a := range addrs {
		ip, _, err := net.ParseCIDR(a.String())
		if err != nil {
			continue
		}
		addr := net.JoinHostPort(ip.String(), strconv.Itoa(port))
		if validCandidate(addr) && !slices.Contains(addresses, addr) {
			addresses = append(addresses, addr)
		}
	}
	slices.Sort(addresses)
	if len(addresses) > maxCandidates {
		addresses = addresses[:maxCandidates]
	}
	if len(addresses) == 0 || len(id.Cert.Certificate) == 0 {
		return nil
	}
	signer, ok := id.Cert.PrivateKey.(crypto.Signer)
	if !ok {
		return nil
	}
	payload := candidatePayload(node, addresses)
	var msg []byte
	var opts crypto.SignerOpts
	if _, ok := signer.Public().(ed25519.PublicKey); ok {
		msg = payload
		opts = crypto.Hash(0)
	} else {
		h := sha256.Sum256(payload)
		msg = h[:]
		opts = crypto.SHA256
	}
	sig, err := signer.Sign(rand.Reader, msg, opts)
	if err != nil {
		return nil
	}
	return &Candidates{Addresses: addresses, Cert: base64.StdEncoding.EncodeToString(id.Cert.Certificate[0]), Signature: hex.EncodeToString(sig)}
}

func verifiedCandidates(node, pin string, c *Candidates) []string {
	if c == nil || len(c.Addresses) == 0 || len(c.Addresses) > maxCandidates || len(c.Cert) > 16384 || len(c.Signature) > 256 {
		return nil
	}
	for _, a := range c.Addresses {
		if !validCandidate(a) {
			return nil
		}
	}
	der, e := base64.StdEncoding.DecodeString(c.Cert)
	if e != nil {
		return nil
	}
	if verifyPinnedFingerprint(pin)([][]byte{der}, nil) != nil {
		return nil
	}
	cert, e := x509.ParseCertificate(der)
	if e != nil {
		return nil
	}
	sig, e := hex.DecodeString(c.Signature)
	if e != nil {
		return nil
	}
	payload := candidatePayload(node, c.Addresses)
	switch pub := cert.PublicKey.(type) {
	case ed25519.PublicKey:
		if !ed25519.Verify(pub, payload, sig) {
			return nil
		}
	case *ecdsa.PublicKey:
		h := sha256.Sum256(payload)
		if !ecdsa.VerifyASN1(pub, h[:], sig) {
			return nil
		}
	default:
		return nil
	}
	return c.Addresses
}

// Start the direct listener only for a live registered control session. Closing
// it closes outstanding direct streams as well (revoke / control loss).
func directListener(ctx context.Context, node string, self Identity, peer string, serve func(context.Context, net.Conn) error) (*Candidates, func()) {
	ln, e := net.Listen("tcp4", "0.0.0.0:0")
	if e != nil {
		return nil, func() {}
	}
	candidates := signedCandidates(node, self, ln.Addr().(*net.TCPAddr).Port)
	if candidates == nil {
		ln.Close()
		return nil, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	active := map[net.Conn]bool{}
	closed := false
	stop := func() {
		cancel()
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		closed = true
		for c := range active {
			c.Close()
		}
	}
	go func() { <-ctx.Done(); stop() }()
	go func() {
		for {
			c, e := ln.Accept()
			if e != nil {
				return
			}
			mu.Lock()
			if closed || len(active) >= 32 {
				mu.Unlock()
				c.Close()
				continue
			}
			active[c] = true
			mu.Unlock()
			go func() {
				defer func() { c.Close(); mu.Lock(); delete(active, c); mu.Unlock() }()
				c.SetDeadline(time.Now().Add(3 * time.Second))
				tc, e := WrapServerE2EE(c, self, peer)
				if e != nil {
					return
				}
				tc.SetDeadline(time.Time{})
				_ = serve(ctx, tc)
			}()
		}
	}()
	return candidates, stop
}

type PathInfo struct {
	Transport string `json:"transport"`
	ConnectMs int64  `json:"connect_ms"`
	Address   string `json:"address,omitempty"`
	Fallback  string `json:"fallback_reason,omitempty"`
}

type pathConn struct {
	net.Conn
	path PathInfo
}

func (c *pathConn) PathInfo() PathInfo { return c.path }

type PathDialer struct {
	mu    sync.Mutex
	hints map[string]candidateCache
	paths map[string]PathInfo
}
type candidateCache struct {
	addresses []string
	until     time.Time
}

func (d *PathDialer) Last(key string) PathInfo { d.mu.Lock(); defer d.mu.Unlock(); return d.paths[key] }

// Race only authenticated connections. No application request is sent until one
// path wins, and the loser is always closed. Never retry a dispatched operation.
func (d *PathDialer) Dial(ctx context.Context, gateway string, key FabricKey, id Identity, node, pin string) (net.Conn, error) {
	cacheKey := gateway + "\n" + node + "\n" + pin
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		conn      net.Conn
		err       error
		path      string
		connectMs int64
	}
	results := make(chan result)
	send := func(r result) {
		select {
		case results <- r:
		case <-raceCtx.Done():
			if r.conn != nil {
				r.conn.Close()
			}
		}
	}
	direct := func(addr string) {
		t := time.Now()
		c, e := (&net.Dialer{}).DialContext(raceCtx, "tcp", addr)
		if e == nil {
			c, _, e = DialAgentE2EEWithIdentity(raceCtx, gateway, key, id, node, pin, c)
		}
		send(result{c, e, "direct", time.Since(t).Milliseconds()})
	}
	relayStarted, relayDone := false, false
	launchRelay := func() {
		if relayStarted {
			return
		}
		relayStarted = true
		go func() {
			t := time.Now()
			c, _, e := DialAgentE2EEWithTLS(raceCtx, gateway, key, id, node, pin)
			send(result{c, e, "relay", time.Since(t).Milliseconds()})
		}()
	}
	d.mu.Lock()
	hint, ok := d.hints[cacheKey]
	d.mu.Unlock()
	discoveries := make(chan candidateCache, 1)
	discovering := !ok || time.Now().After(hint.until)
	if discovering {
		go func() {
			// Discovery is not an application connection: do not inherit
			// its caller's HTTP GotConn trace (which marks possible delivery).
			discovery, stop := context.WithTimeout(context.Background(), time.Second)
			detach := context.AfterFunc(raceCtx, stop)
			defer detach()
			defer stop()
			agents, _, e := ListGatewayAgents(discovery, gateway, key)
			next := candidateCache{}
			if e == nil {
				for _, a := range agents {
					if a.NodeID == node {
						next = candidateCache{addresses: verifiedCandidates(node, pin, a.Candidates), until: time.Now().Add(15 * time.Second)}
						break
					}
				}
				if !next.until.IsZero() {
					d.mu.Lock()
					if d.hints == nil {
						d.hints = map[string]candidateCache{}
					}
					d.hints[cacheKey] = next
					d.mu.Unlock()
				}
			}
			discoveries <- next
		}()
	}
	attempted := map[string]bool{}
	remaining := 0
	launchDirect := func(addrs []string) {
		for _, a := range addrs {
			if !attempted[a] {
				attempted[a] = true
				remaining++
				go direct(a)
			}
		}
	}
	launchDirect(hint.addresses)
	reason := "no authenticated direct candidates"
	if remaining > 0 {
		reason = "direct candidates did not connect within 150ms"
	}
	if remaining == 0 && !discovering {
		launchRelay()
	}
	timer := time.NewTimer(DirectHeadStart)
	defer timer.Stop()
	var last error
	for {
		if remaining == 0 && !discovering {
			if relayDone {
				break
			}
			launchRelay()
		}
		select {
		case <-ctx.Done():
			last = ctx.Err()
			goto failed
		case <-timer.C:
			launchRelay()
		case next := <-discoveries:
			discovering = false
			launchDirect(next.addresses)
			if remaining > 0 {
				reason = "direct candidates did not connect within 150ms"
			}
		case r := <-results:
			if r.err == nil && r.conn != nil {
				if ctx.Err() != nil {
					r.conn.Close()
					last = ctx.Err()
					goto failed
				}
				p := PathInfo{Transport: r.path, ConnectMs: r.connectMs, Address: r.conn.RemoteAddr().String()}
				if r.path == "relay" {
					p.Fallback = reason
				}
				d.mu.Lock()
				if d.paths == nil {
					d.paths = map[string]PathInfo{}
				}
				d.paths[cacheKey] = p
				d.mu.Unlock()
				return &pathConn{Conn: r.conn, path: p}, nil
			}
			if r.err != nil {
				last = r.err
			}
			if r.path == "direct" {
				remaining--
				if remaining == 0 {
					reason = "direct candidates failed"
					d.mu.Lock()
					delete(d.hints, cacheKey)
					d.mu.Unlock()
				}
			} else {
				relayDone = true
			}
		}
	}
failed:
	d.mu.Lock()
	if d.paths == nil {
		d.paths = map[string]PathInfo{}
	}
	d.paths[cacheKey] = PathInfo{Transport: "offline", Fallback: reason}
	d.mu.Unlock()
	if last == nil {
		last = errors.New("no authenticated connection")
	}
	return nil, last
}

func (d *PathDialer) Path(gateway, node, pin string) PathInfo {
	return d.Last(gateway + "\n" + node + "\n" + pin)
}

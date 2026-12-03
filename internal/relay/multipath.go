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
const verifiedDirectHintTTL = 10 * time.Minute
const discoveredCandidateTTL = 90 * time.Second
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

func LocalPrivateAddresses(port int) []string {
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
	return addresses
}

func signedCandidates(node string, id Identity, port int) *Candidates {
	return signCandidateAddresses(node, id, LocalPrivateAddresses(port))
}

func signCandidateAddresses(node string, id Identity, addresses []string) *Candidates {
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

// Start a pinned direct listener for its authenticated enrollment lifetime.
// Closing it also closes outstanding direct streams.
func directListener(ctx context.Context, node string, self Identity, peer string, serve func(context.Context, net.Conn) error, nearby ...NearbyOptions) (*Candidates, func()) {
	ln, e := net.Listen("tcp4", "0.0.0.0:0")
	if e != nil {
		return nil, func() {}
	}
	candidates := signedCandidates(node, self, ln.Addr().(*net.TCPAddr).Port)
	if candidates == nil && (len(nearby) == 0 || !nearby[0].Independent) {
		ln.Close()
		return nil, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	if len(nearby) > 0 {
		go runNearbyResponder(ctx, nearby[0], node, self, ln.Addr().(*net.TCPAddr).Port)
	}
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
	mu          sync.Mutex
	hints       map[string]candidateCache
	discovered  map[string]candidateCache
	paths       map[string]PathInfo
	discoveries map[string]*candidateFlight
}
type candidateCache struct {
	addresses []string
	until     time.Time
	nearby    bool
}

// Share discovery only, never the authenticated connection or application
// request. A caller cancelling cannot cancel the other callers' discovery.
type candidateFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	result  candidateCache
}

func (d *PathDialer) sharedDiscovery(ctx context.Context, key string, source func(context.Context) candidateCache) candidateCache {
	if ctx.Err() != nil {
		return candidateCache{}
	}
	d.mu.Lock()
	f := d.discoveries[key]
	if f == nil {
		if d.discoveries == nil {
			d.discoveries = map[string]*candidateFlight{}
		}
		c, cancel := context.WithTimeout(context.Background(), 3500*time.Millisecond)
		f = &candidateFlight{done: make(chan struct{}), cancel: cancel}
		d.discoveries[key] = f
		go func(f *candidateFlight) {
			result := source(c)
			cancel()
			d.mu.Lock()
			f.result = result
			if d.discoveries[key] == f {
				delete(d.discoveries, key)
			}
			close(f.done)
			d.mu.Unlock()
		}(f)
	}
	f.waiters++
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		f.waiters--
		if f.waiters == 0 && d.discoveries[key] == f {
			delete(d.discoveries, key)
			f.cancel()
		}
	}()
	select {
	case <-ctx.Done():
		return candidateCache{}
	case <-f.done:
		return f.result
	}
}

func (d *PathDialer) Last(key string) PathInfo { d.mu.Lock(); defer d.mu.Unlock(); return d.paths[key] }

// Race only authenticated connections. No application request is sent until one
// path wins, and the loser is always closed. Never retry a dispatched operation.
func (d *PathDialer) Dial(ctx context.Context, gateway string, key FabricKey, id Identity, node, pin string) (net.Conn, error) {
	return d.DialWithNearby(ctx, gateway, key, id, node, pin, false)
}
func (d *PathDialer) DialWithNearby(ctx context.Context, gateway string, key FabricKey, id Identity, node, pin string, nearby bool) (net.Conn, error) {
	timer := time.NewTimer(DirectHeadStart)
	defer timer.Stop()
	sources := pathSources{
		discover: func(ctx context.Context) candidateCache {
			if gateway == "" {
				return candidateCache{}
			}
			agents, _, e := ListGatewayAgents(ctx, gateway, key)
			if e != nil {
				return candidateCache{}
			}
			for _, a := range agents {
				if a.NodeID == node {
					addrs := verifiedCandidates(node, pin, a.Candidates)
					if len(addrs) > 0 {
						cacheKey := gateway + "\n" + node + "\n" + pin
						d.mu.Lock()
						if d.discovered == nil {
							d.discovered = map[string]candidateCache{}
						}
						d.discovered[cacheKey] = candidateCache{addresses: slices.Clone(addrs), until: time.Now().Add(discoveredCandidateTTL)}
						d.mu.Unlock()
					}
					return candidateCache{addresses: addrs, until: time.Now().Add(discoveredCandidateTTL)}
				}
			}
			return candidateCache{}
		},
		direct: func(ctx context.Context, addr string) (net.Conn, error) {
			c, e := (&net.Dialer{Timeout: 2500 * time.Millisecond, KeepAlive: 20 * time.Second}).DialContext(ctx, "tcp", addr)
			if e != nil {
				return nil, e
			}
			c, _, e = DialAgentE2EEWithIdentity(ctx, gateway, key, id, node, pin, c)
			return c, e
		},
		relay: func(ctx context.Context) (net.Conn, error) {
			if gateway == "" {
				return nil, errors.New("设备未配置中继")
			}
			c, _, e := DialAgentE2EEWithTLS(ctx, gateway, key, id, node, pin)
			return c, e
		},
		headStart: timer.C,
	}
	if nearby {
		sources.nearby = func(ctx context.Context) candidateCache {
			a := lookupNearby(ctx, node, pin)
			if len(a) == 0 {
				return candidateCache{}
			}
			return candidateCache{addresses: a, until: time.Now().Add(discoveredCandidateTTL)}
		}
	}
	cacheKey := gateway + "\n" + node + "\n" + pin
	authKey := cacheKey + "\n" + key.PubHex + "\n" + id.Fingerprint
	discover := sources.discover
	sources.discover = func(ctx context.Context) candidateCache { return d.sharedDiscovery(ctx, authKey+"\nrelay", discover) }
	if nearby {
		source := sources.nearby
		sources.nearby = func(ctx context.Context) candidateCache { return d.sharedDiscovery(ctx, authKey+"\nnearby", source) }
	}
	return d.race(ctx, cacheKey, sources)
}

// pathSources is deliberately private: tests exercise the production race using
// in-memory transports and a manually released head-start gate.
type pathSources struct {
	discover  func(context.Context) candidateCache
	nearby    func(context.Context) candidateCache
	direct    func(context.Context, string) (net.Conn, error)
	relay     func(context.Context) (net.Conn, error)
	headStart <-chan time.Time
}

func (d *PathDialer) race(ctx context.Context, cacheKey string, sources pathSources) (net.Conn, error) {
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		conn      net.Conn
		err       error
		path      string
		connectMs int64
		address   string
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
		c, e := sources.direct(raceCtx, addr)
		send(result{c, e, "direct", time.Since(t).Milliseconds(), addr})
	}
	relayStarted, relayDone := false, false
	launchRelay := func() {
		if relayStarted {
			return
		}
		relayStarted = true
		go func() {
			t := time.Now()
			c, e := sources.relay(raceCtx)
			send(result{c, e, "relay", time.Since(t).Milliseconds(), ""})
		}()
	}
	d.mu.Lock()
	hint, ok := d.hints[cacheKey]
	discHint, discOK := d.discovered[cacheKey]
	d.mu.Unlock()
	if ok && (hint.nearby != (sources.nearby != nil) || time.Now().After(hint.until)) {
		hint = candidateCache{}
		ok = false
	}
	if discOK && time.Now().After(discHint.until) {
		discHint = candidateCache{}
		discOK = false
	}
	discoveries := make(chan candidateCache, 2)
	discovering := 0
	discoveryStarted := false
	startDiscovery := func() {
		if discoveryStarted {
			return
		}
		discoveryStarted = true
		for _, source := range []func(context.Context) candidateCache{sources.discover, sources.nearby} {
			if source == nil {
				continue
			}
			discovering++
			go func(source func(context.Context) candidateCache) {
				discovery, stop := context.WithTimeout(context.Background(), 3500*time.Millisecond)
				detach := context.AfterFunc(raceCtx, stop)
				defer detach()
				defer stop()
				next := source(discovery)
				next.nearby = sources.nearby != nil
				discoveries <- next
			}(source)
		}
	}
	if !ok || time.Now().After(hint.until) {
		startDiscovery()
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
	if !ok && discOK {
		launchDirect(discHint.addresses)
	}
	reason := "no authenticated direct candidates"
	if remaining > 0 {
		reason = "direct candidates did not connect within 150ms"
	}
	if remaining == 0 && discovering == 0 {
		launchRelay()
	}
	var last error
	for {
		if remaining == 0 && discovering == 0 {
			if relayDone {
				break
			}
			launchRelay()
		}
		select {
		case <-ctx.Done():
			last = ctx.Err()
			goto failed
		case <-sources.headStart:
			launchRelay()
		case next := <-discoveries:
			discovering--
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
				// Only a successful authenticated direct dial updates the cache.
				// Discovery goroutines never write, so late stale hints cannot
				// overwrite a working address after the race has returned.
				if r.path == "direct" {
					if d.hints == nil {
						d.hints = map[string]candidateCache{}
					}
					d.hints[cacheKey] = candidateCache{addresses: []string{r.address}, until: time.Now().Add(verifiedDirectHintTTL), nearby: sources.nearby != nil}
				}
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
					if current := d.hints[cacheKey]; slices.Equal(current.addresses, hint.addresses) && current.until.Equal(hint.until) {
						delete(d.hints, cacheKey)
					}
					delete(d.discovered, cacheKey)
					d.mu.Unlock()
					startDiscovery()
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

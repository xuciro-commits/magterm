package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

const pairPrefix = "mtpair1_"
const pairWindowTTL = 5 * time.Minute

type pairCode struct {
	Node      string   `json:"node"`
	Pin       string   `json:"pin"`
	Secret    string   `json:"secret"`
	Expires   int64    `json:"expires"`
	Addresses []string `json:"addresses,omitempty"`
}
type pairRequest struct {
	Secret string `json:"secret"`
	Name   string `json:"name"`
	Ticket string `json:"ticket"`
}
type pairWindow struct {
	code   pairCode
	cancel context.CancelFunc
	server *http.Server
	used   bool
}
type NearbyPairing struct {
	store  *engine.Store
	ctx    context.Context
	mu     sync.Mutex
	window *pairWindow
}

func NewNearbyPairing(ctx context.Context, s *engine.Store) *NearbyPairing {
	return &NearbyPairing{ctx: ctx, store: s}
}
func (m *NearbyPairing) Close() {
	m.mu.Lock()
	w := m.window
	m.window = nil
	m.mu.Unlock()
	if w != nil {
		w.cancel()
		w.server.Close()
	}
}

// Binding status exposes only the lease expiry, never the join ticket or code.
func (m *NearbyPairing) Binding() (bool, int64) {
	b, e := os.ReadFile(joinedStatePath(m.store.Dir))
	if e != nil {
		return false, 0
	}
	var jb JoinBundle
	if json.Unmarshal(b, &jb) != nil || !jb.NearbyPass {
		return false, 0
	}
	return true, m.store.NearbyPassExpiry(jb.Ticket)
}
func (m *NearbyPairing) Unbind() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old := m.window; old != nil {
		m.window = nil
		old.cancel()
		go old.server.Close()
	}
	b, e := os.ReadFile(joinedStatePath(m.store.Dir))
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	var jb JoinBundle
	if e = json.Unmarshal(b, &jb); e != nil {
		return e
	}
	if !jb.NearbyPass {
		return errors.New("当前设备使用原有接入方式，请使用原有解除绑定入口")
	}
	if e = m.store.RevokeNearbyPass(jb.Ticket); e != nil {
		return e
	}
	return RemoveJoinedBundle(m.store.Dir)
}

func encodePairCode(c pairCode) string {
	b, _ := json.Marshal(c)
	return pairPrefix + base64.RawURLEncoding.EncodeToString(b)
}
func decodePairCode(raw string, now time.Time) (pairCode, error) {
	var c pairCode
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, pairPrefix) || len(raw) > 2048 {
		return c, errors.New("无效配对码")
	}
	b, e := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(raw, pairPrefix))
	if e != nil || json.Unmarshal(b, &c) != nil {
		return c, errors.New("无效配对码")
	}
	validHex := func(s, prefix string, n int) bool {
		v, e := hex.DecodeString(strings.TrimPrefix(s, prefix))
		return strings.HasPrefix(s, prefix) && len(v) == n && e == nil
	}
	if !validHex(c.Node, "nd_", 8) || !validHex(c.Pin, "fp_", 32) || !validHex(c.Secret, "", 32) || c.Expires <= now.Unix() || c.Expires > now.Add(pairWindowTTL+time.Minute).Unix() {
		return pairCode{}, errors.New("配对码无效或已过期")
	}
	if len(c.Addresses) > 16 {
		return pairCode{}, errors.New("配对码地址无效")
	}
	for _, addr := range c.Addresses {
		a, e := netip.ParseAddrPort(addr)
		if e != nil || a.Port() == 0 || !a.Addr().Is4() || !(a.Addr().IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(a.Addr())) {
			return pairCode{}, errors.New("配对码地址无效")
		}
	}
	return c, nil
}
func (m *NearbyPairing) Open() (string, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old := m.window; old != nil {
		m.window = nil
		old.cancel()
		go old.server.Close()
	}
	if !m.store.NearbyEnabled() {
		return "", 0, errors.New("请先开启局域网发现")
	}
	if _, e := os.Stat(joinedStatePath(m.store.Dir)); !errors.Is(e, os.ErrNotExist) {
		return "", 0, errors.New("设备已绑定，请先在本机解除绑定")
	}
	key, e := m.store.FabricKey()
	if e != nil {
		return "", 0, e
	}
	id, e := m.store.ControllerTLS()
	if e != nil {
		return "", 0, e
	}
	secret, e := engine.Random(32)
	if e != nil {
		return "", 0, e
	}
	ln, e := net.Listen("tcp4", "0.0.0.0:0")
	if e != nil {
		return "", 0, e
	}
	ctx, cancel := context.WithTimeout(m.ctx, pairWindowTTL)
	deadline, _ := ctx.Deadline()
	w := &pairWindow{code: pairCode{Node: key.NodeID, Pin: id.Fingerprint, Secret: secret, Expires: deadline.Unix(), Addresses: relay.LocalPrivateAddresses(ln.Addr().(*net.TCPAddr).Port)}, cancel: cancel}
	handler := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/pair" || r.TLS == nil || len(r.TLS.PeerCertificates) != 1 {
			http.Error(rw, "authentication required", 403)
			return
		}
		ip, _, e := net.SplitHostPort(r.RemoteAddr)
		peer, pe := netip.ParseAddr(ip)
		if e != nil || pe != nil || !peer.Is4() || !(peer.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(peer)) {
			http.Error(rw, "source not private", 403)
			return
		}
		var req pairRequest
		if e = json.NewDecoder(http.MaxBytesReader(rw, r.Body, 16<<10)).Decode(&req); e != nil {
			http.Error(rw, "invalid", 400)
			return
		}
		if subtle.ConstantTimeCompare([]byte(req.Secret), []byte(w.code.Secret)) != 1 {
			http.Error(rw, "invalid pairing code", 403)
			return
		}
		ticket, e := relay.ParseAndVerifyJoinTicket(req.Ticket, true)
		if _, ve := relay.ValidateAddress(ticket.Gateway); ticket.Gateway != "" && ve != nil {
			http.Error(rw, "invalid relay", 400)
			return
		}
		if e != nil || ticket.Mode != "owned" || ticket.EndpointPub != "" || req.Name != "nearby-"+strings.TrimPrefix(key.NodeID, "nd_") {
			http.Error(rw, "invalid", 400)
			return
		}
		ctrlCert := r.TLS.PeerCertificates[0].Raw
		ctrlPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ctrlCert})
		ctrlFP := certificatePin(ctrlCert)
		pk, e := x509.MarshalPKCS8PrivateKey(id.Cert.PrivateKey)
		if e != nil {
			http.Error(rw, "unavailable", 500)
			return
		}
		jb := JoinBundle{Name: req.Name, NodeID: key.NodeID, Ticket: req.Ticket, EPPub: key.PubHex,
			ProofSig: hex.EncodeToString(ed25519.Sign(key.Priv, []byte("mpagent-v1|"+ticket.CtrlPub+"|"+key.NodeID+"|"+ticket.Sig))),
			CtrlPEM:  string(ctrlPEM), CtrlFP: ctrlFP,
			CertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: id.Cert.Certificate[0]})),
			KeyPEM:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})), NearbyPass: true}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.window != w || w.used || ctx.Err() != nil || !m.store.NearbyEnabled() {
			http.Error(rw, "expired or used", 403)
			return
		}
		if e = m.store.CreateNearbyPass(jb.Ticket, time.Now()); e != nil {
			http.Error(rw, "unavailable", 500)
			return
		}
		if e = saveNewJoinedBundle(m.store.Dir, jb); e != nil {
			_ = m.store.RevokeNearbyPass(jb.Ticket)
			http.Error(rw, "already bound or unavailable", 409)
			return
		}
		w.used = true
		write(rw, 200, map[string]bool{"paired": true})

		w.cancel()
	})
	w.server = &http.Server{Handler: handler, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 8 << 10, TLSConfig: &tls.Config{Certificates: []tls.Certificate{id.Cert}, MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert}}
	m.window = w
	go func() { _ = w.server.Serve(tls.NewListener(ln, w.server.TLSConfig)); ln.Close() }()
	go relay.RunPairingAdvertisement(ctx, key.NodeID, id, ln.Addr().(*net.TCPAddr).Port)
	go func() {
		<-ctx.Done()
		shutdown, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		_ = w.server.Shutdown(shutdown)
		_ = w.server.Close()
	}()
	return encodePairCode(w.code), w.code.Expires, nil
}
func certificatePin(der []byte) string { return fmt.Sprintf("fp_%x", sha256Sum(der)) }
func sha256Sum(b []byte) [32]byte      { return sha256.Sum256(b) }

// Pairing creates the existing joined bundle locally; the endpoint private
// key never leaves the device. O_EXCL publication is atomic and cannot replace
// an existing owner binding.
func saveNewJoinedBundle(dir string, jb JoinBundle) error {
	if _, _, _, e := DecodeJoinBundle(EncodeJoinBundle(jb)); e != nil {
		return e
	}
	b, e := json.Marshal(jb)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".nearby-join-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(append(b, '\n')); e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	return os.Link(f.Name(), joinedStatePath(dir))
}

func (s Server) PairNearby(ctx context.Context, raw, label string) (engine.Node, error) {
	c, e := decodePairCode(raw, time.Now())
	if e != nil {
		return engine.Node{}, e
	}
	if !s.Store.NearbyEnabled() {
		return engine.Node{}, errors.New("请先开启局域网发现")
	}
	norm := s.Store.RelayAddress()
	if norm != "" {
		norm, e = relay.ValidateAddress(norm)
		if e != nil {
			return engine.Node{}, e
		}
	}
	name := "nearby-" + strings.TrimPrefix(c.Node, "nd_")
	if existing, e := s.Store.Node(name); e == nil {
		if existing.IsRelay() && existing.SSHConfig == c.Node && existing.SSHIdentity == c.Pin {
			if s.Store.ProbeOneNode(ctx, existing).Online {
				return existing, nil
			}
			return existing, engine.WithEffect(errors.New("设备已登记但未上线；请检查目标设备的绑定状态，不要重复配对"), engine.EffectUnknown)
		}
		return engine.Node{}, errors.New("设备名称已占用")
	}
	key, e := s.Store.FabricKey()
	if e != nil {
		return engine.Node{}, e
	}
	if key.NodeID == c.Node {
		return engine.Node{}, errors.New("不能将本机配对到自身")
	}
	identity, e := s.Store.ControllerTLS()
	if e != nil {
		return engine.Node{}, e
	}
	addresses := relay.LookupPairingAddresses(ctx, c.Node, c.Pin)
	for _, addr := range c.Addresses {
		if !slices.Contains(addresses, addr) {
			addresses = append(addresses, addr)
		}
	}
	if len(addresses) == 0 {
		return engine.Node{}, errors.New("未发现与配对码匹配的设备")
	}
	ticket, _, e := relay.SignCompatJoinTicket(key, norm, "", "owned", 0, 365*24*time.Hour)
	if e != nil {
		return engine.Node{}, e
	}
	payload, _ := json.Marshal(pairRequest{Secret: c.Secret, Name: name, Ticket: ticket})
	// Discoverable address hints are accepted only after the pin from the
	// owner's code is verified. Never submit a code to multiple endpoints.
	conn, e := dialPairing(ctx, identity, c.Pin, addresses)
	if e != nil {
		return engine.Node{}, e
	}

	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	// Persist the local enrollment first. An ambiguous acknowledgment leaves
	// a recoverable offline node instead of an unmanageable remote binding.
	node, e := s.Store.AddNearbyNode(engine.Admin, engine.NodeCreate{Name: name, Label: label, Mode: "relay", URL: norm, SSHConfig: c.Node, SSHIdentity: c.Pin, DefaultCwd: "~", Tags: []string{"nearby:paired"}})
	if e != nil {
		return engine.Node{}, e
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, "https://nearby/pair", bytes.NewReader(payload))
	if e != nil {
		return node, e
	}
	req.Close = true
	req.Header.Set("Content-Type", "application/json")
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if e = req.Write(conn); e != nil {
		return node, engine.WithEffect(e, engine.EffectUnknown)
	}
	resp, e := http.ReadResponse(bufio.NewReader(conn), req)
	if e != nil {
		return node, engine.WithEffect(e, engine.EffectUnknown)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		// An explicit rejection means no join occurred for this request.
		if resp.StatusCode/100 == 4 {
			_, _ = s.Store.DB.Exec("DELETE FROM nodes WHERE name=? AND (SELECT id FROM node_identity WHERE name=?)=?", node.Name, node.Name, node.Identity)
			return engine.Node{}, fmt.Errorf("目标设备拒绝配对 (HTTP %d)", resp.StatusCode)
		}
		return node, engine.WithEffect(errors.New("目标配对结果未知，请检查设备列表"), engine.EffectUnknown)
	}
	var result struct {
		Paired bool `json:"paired"`
	}
	if e = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&result); e != nil || !result.Paired {
		return node, engine.WithEffect(errors.New("配对回执不确定，请检查设备列表"), engine.EffectUnknown)
	}
	return node, nil
}

// Pairing only races authenticated connections. The one-time secret is sent
// once, after a pinned peer wins, never on every candidate or on retry.
func dialPairing(ctx context.Context, id relay.Identity, pin string, addresses []string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	type result struct {
		conn net.Conn
		err  error
	}
	results := make(chan result)
	for _, addr := range addresses {
		go func(addr string) {
			raw, e := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			var conn net.Conn
			if e == nil {
				deadline, _ := ctx.Deadline()
				_ = raw.SetDeadline(deadline)
				stop := context.AfterFunc(ctx, func() { raw.Close() })
				tc, err := relay.WrapClientE2EE(raw, id, pin)
				stop()
				if err == nil {
					conn = tc
				}
				e = err
			}
			select {
			case results <- result{conn, e}:
			case <-ctx.Done():
				if conn != nil {
					conn.Close()
				}
			}
		}(addr)
	}
	var last error
	for range addresses {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case r := <-results:
			last = r.err
			if r.err == nil && r.conn != nil {
				if ctx.Err() != nil {
					r.conn.Close()
					return nil, ctx.Err()
				}
				return r.conn, nil
			}
		}
	}
	return nil, fmt.Errorf("配对设备认证连接失败: %w", last)
}

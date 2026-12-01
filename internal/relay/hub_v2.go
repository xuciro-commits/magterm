package relay

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// AgentRegistration is the public routing metadata announced by an outbound
// Endpoint over its persistent /v2/agent control channel.
type AgentRegistration struct {
	NodeID      string `json:"node_id"`
	Name        string `json:"name"`
	Hostname    string `json:"hostname"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	Mode        string `json:"mode"` // "owned" | "assist"
	EPPubHex    string `json:"ep_pub"`
	EPPubKeyID  string `json:"ep_pub_id"` // "pk_<hex>"
	Ticket      string `json:"ticket"`
	ExpiresAt   int64  `json:"expires_at,omitempty"` // unix ms (0 = no lease expiry)
	ConnectedAt int64  `json:"connected_at"`
	ProofSig    string `json:"proof_sig"`
}

type AgentControlMsg struct {
	Type     string `json:"type"` // "hello" | "ping" | "pong" | "open_stream" | "revoke" | "ack"
	StreamID string `json:"stream_id,omitempty"`
	Ts       int64  `json:"ts,omitempty"`
	Error    string `json:"error,omitempty"`
}

type liveAgent struct {
	info    AgentRegistration
	ctrlPub string
	conn    net.Conn
	encMu   sync.Mutex
	enc     *json.Encoder
	lastRTT int64
}

func (a *liveAgent) send(msg AgentControlMsg) error {
	a.encMu.Lock()
	defer a.encMu.Unlock()
	_ = a.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := a.enc.Encode(msg)
	_ = a.conn.SetWriteDeadline(time.Time{})
	return err
}

// AgentView is returned to an authenticated Controller querying GET /v2/agents.
type AgentView struct {
	NodeID      string `json:"node_id"`
	Name        string `json:"name"`
	Hostname    string `json:"hostname"`
	OS          string `json:"os"`
	Arch        string `json:"arch"`
	Mode        string `json:"mode"`
	EPPubKeyID  string `json:"ep_pub_id"`
	ExpiresAt   int64  `json:"expires_at,omitempty"`
	ConnectedAt int64  `json:"connected_at"`
}

func (h *Hub) ensureV2() {
	if h.agents == nil {
		h.agents = make(map[string]map[string]*liveAgent)
	}
}

func (h *Hub) registerAgent(ctrlPub string, a *liveAgent) {
	h.mu.Lock()
	h.ensureV2()
	byNode, ok := h.agents[ctrlPub]
	if !ok {
		byNode = make(map[string]*liveAgent)
		h.agents[ctrlPub] = byNode
	}
	if prev, exists := byNode[a.info.NodeID]; exists && prev != a {
		_ = prev.conn.Close()
	}
	byNode[a.info.NodeID] = a
	h.mu.Unlock()
}

func (h *Hub) unregisterAgent(ctrlPub, nodeID string, target *liveAgent) {
	h.mu.Lock()
	if byNode, ok := h.agents[ctrlPub]; ok {
		if cur, ok2 := byNode[nodeID]; ok2 && (target == nil || cur == target) {
			delete(byNode, nodeID)
		}
		if len(byNode) == 0 {
			delete(h.agents, ctrlPub)
		}
	}
	h.mu.Unlock()
}

func (h *Hub) listAgents(ctrlPub string) []AgentView {
	nowMs := time.Now().UnixMilli()
	h.mu.Lock()
	defer h.mu.Unlock()
	byNode := h.agents[ctrlPub]
	out := make([]AgentView, 0, len(byNode))
	for id, ag := range byNode {
		if ag.info.ExpiresAt > 0 && nowMs >= ag.info.ExpiresAt {
			_ = ag.conn.Close()
			delete(byNode, id)
			continue
		}
		out = append(out, AgentView{
			NodeID:      ag.info.NodeID,
			Name:        ag.info.Name,
			Hostname:    ag.info.Hostname,
			OS:          ag.info.OS,
			Arch:        ag.info.Arch,
			Mode:        ag.info.Mode,
			EPPubKeyID:  ag.info.EPPubKeyID,
			ExpiresAt:   ag.info.ExpiresAt,
			ConnectedAt: ag.info.ConnectedAt,
		})
	}
	return out
}

func (h *Hub) getAgent(ctrlPub, nodeID string) (*liveAgent, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if byNode, ok := h.agents[ctrlPub]; ok {
		ag, ok2 := byNode[nodeID]
		if ok2 && ag.info.ExpiresAt > 0 && time.Now().UnixMilli() >= ag.info.ExpiresAt {
			return nil, false
		}
		return ag, ok2
	}
	return nil, false
}

func (h *Hub) TotalOnlineAgents() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, m := range h.agents {
		n += len(m)
	}
	return n
}

func (h *Hub) mountV2Routes(mux *http.ServeMux) {
	// 1. Persistent Outbound Control Channel from Endpoint -> Gateway
	mux.HandleFunc("GET /v2/agent", func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: magterm-agent\r\nConnection: Upgrade\r\n\r\n")
		if rw.Flush() != nil {
			_ = conn.Close()
			return
		}
		go h.serveAgentControl(conn, rw.Reader)
	})

	// 2. Authenticated Controller Discovery: list online Endpoints under this Controller's FabricKey
	mux.HandleFunc("GET /v2/agents", func(w http.ResponseWriter, r *http.Request) {
		ctrlPub := strings.TrimSpace(r.Header.Get("X-Magterm-Ctrl-Pub"))
		ts := r.Header.Get("X-Magterm-Ts")
		sig := r.Header.Get("X-Magterm-Sig")
		if err := VerifyControllerAuth(ctrlPub, ts, sig, "list_agents"); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(h.listAgents(ctrlPub))
	})

	// 3. Authenticated Controller Revoke: immediately disconnect & terminate an Endpoint
	mux.HandleFunc("POST /v2/revoke-agent", func(w http.ResponseWriter, r *http.Request) {
		ctrlPub := strings.TrimSpace(r.Header.Get("X-Magterm-Ctrl-Pub"))
		target := strings.TrimSpace(r.Header.Get("X-Magterm-Target"))
		ts := r.Header.Get("X-Magterm-Ts")
		sig := r.Header.Get("X-Magterm-Sig")
		if err := VerifyControllerAuth(ctrlPub, ts, sig, "revoke:"+target); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		if ag, ok := h.getAgent(ctrlPub, target); ok {
			_ = ag.send(AgentControlMsg{Type: "revoke", Ts: time.Now().UnixMilli()})
			h.unregisterAgent(ctrlPub, target, ag)
			_ = ag.conn.Close()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"revoked":true}`))
	})

	// 4. On-Demand E2EE Stream Bridge: Controller upgrades with target NodeID -> Gateway wakes Endpoint -> splices TLS 1.3 stream
	mux.HandleFunc("GET /v2/bridge", func(w http.ResponseWriter, r *http.Request) {
		role := strings.TrimSpace(r.Header.Get("X-Magterm-Role"))
		switch role {
		case "controller":
			ctrlPub := strings.TrimSpace(r.Header.Get("X-Magterm-Ctrl-Pub"))
			target := strings.TrimSpace(r.Header.Get("X-Magterm-Target"))
			ts := r.Header.Get("X-Magterm-Ts")
			sig := r.Header.Get("X-Magterm-Sig")
			if err := VerifyControllerAuth(ctrlPub, ts, sig, "bridge:"+target); err != nil {
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
			ag, ok := h.getAgent(ctrlPub, target)
			if !ok {
				http.Error(w, "target endpoint offline", http.StatusNotFound)
				return
			}
			streamHex, err := randHex(16)
			if err != nil {
				http.Error(w, "rng failure", http.StatusInternalServerError)
				return
			}
			streamID := "st_" + streamHex
			if err := ag.send(AgentControlMsg{Type: "open_stream", StreamID: streamID, Ts: time.Now().UnixMilli()}); err != nil {
				h.unregisterAgent(ctrlPub, target, ag)
				_ = ag.conn.Close()
				http.Error(w, "endpoint control channel closed", http.StatusBadGateway)
				return
			}
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hijacker.Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: magterm-bridge\r\nConnection: Upgrade\r\n\r\n")
			if rw.Flush() != nil {
				_ = conn.Close()
				return
			}
			var wrapped net.Conn = conn
			if rw.Reader.Buffered() > 0 {
				wrapped = &bufferedConn{Conn: conn, r: rw.Reader}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = h.Pair(ctx, streamID, "controller", wrapped)

		case "endpoint":
			streamID := strings.TrimSpace(r.Header.Get("X-Magterm-Stream"))
			if !strings.HasPrefix(streamID, "st_") {
				http.Error(w, "invalid stream id", http.StatusBadRequest)
				return
			}
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hijacker.Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: magterm-bridge\r\nConnection: Upgrade\r\n\r\n")
			if rw.Flush() != nil {
				_ = conn.Close()
				return
			}
			var wrapped net.Conn = conn
			if rw.Reader.Buffered() > 0 {
				wrapped = &bufferedConn{Conn: conn, r: rw.Reader}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = h.Pair(ctx, streamID, "endpoint", wrapped)

		default:
			http.Error(w, "invalid role", http.StatusBadRequest)
		}
	})
}

func (h *Hub) serveAgentControl(conn net.Conn, initialReader *bufio.Reader) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))

	var r io.Reader = conn
	if initialReader != nil && initialReader.Buffered() > 0 {
		r = io.MultiReader(initialReader, conn)
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 512*1024)
	challenge, e := randHex(32)
	if e != nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if json.NewEncoder(conn).Encode(AgentControlMsg{Type: "challenge", StreamID: challenge}) != nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Time{})
	if !sc.Scan() {
		return
	}
	var reg AgentRegistration
	if err := json.Unmarshal(sc.Bytes(), &reg); err != nil {
		return
	}
	// Owned endpoints can reconnect indefinitely using their signed ticket;
	// assist endpoints enforce lease expiry.
	ticket, err := ParseAndVerifyJoinTicket(reg.Ticket, false)
	if err != nil {
		_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: err.Error()})
		return
	}
	if ticket.Mode == "assist" && reg.ExpiresAt > 0 && time.Now().UnixMilli() >= reg.ExpiresAt {
		_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "assist lease expired"})
		return
	}
	if strings.HasPrefix(ticket.EndpointPub, "sh_") {
		wantHash := strings.TrimPrefix(ticket.EndpointPub, "sh_")
		wantNodeID := "nd_" + wantHash[:16]
		secretBytes, err := hex.DecodeString(strings.TrimSpace(reg.ProofSig))
		sum := sha256Sum(secretBytes)
		gotHash := hex.EncodeToString(sum[:])
		if err != nil || len(secretBytes) != 32 || reg.NodeID != wantNodeID || subtle.ConstantTimeCompare([]byte(gotHash), []byte(wantHash)) != 1 {
			_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "endpoint token proof invalid"})
			return
		}
	} else {
		epPubBytes, err := hex.DecodeString(strings.TrimSpace(reg.EPPubHex))
		if err != nil || len(epPubBytes) != ed25519.PublicKeySize {
			_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "invalid endpoint pubkey"})
			return
		}
		epKey, err := parseEndpointPubIdentity(epPubBytes)
		if err != nil || epKey.NodeID != reg.NodeID || epKey.PubHex != ticket.EndpointPub {
			_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "endpoint node_id mismatch"})
			return
		}
		proofBytes, err := hex.DecodeString(strings.TrimSpace(reg.ProofSig))
		proofMsg := []byte("mtagent-v1|" + ticket.CtrlPub + "|" + reg.NodeID + "|" + ticket.Sig + "|" + challenge)
		if err != nil || len(proofBytes) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(epPubBytes), proofMsg, proofBytes) {
			_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "endpoint proof signature invalid"})
			return
		}
	}

	if ticket.Mode == "enroll" || ticket.Mode == "assist" {
		signedExpiry := ticket.ExpiresAt * 1000
		if reg.ExpiresAt == 0 || signedExpiry < reg.ExpiresAt || ticket.Mode == "enroll" {
			reg.ExpiresAt = signedExpiry
		}
	}
	reg.Mode = ticket.Mode
	reg.EPPubKeyID = "pk_" + strings.ToLower(reg.EPPubHex)
	reg.ConnectedAt = time.Now().UnixMilli()
	if strings.TrimSpace(reg.Name) == "" {
		reg.Name = reg.Hostname
	}

	ag := &liveAgent{
		info:    reg,
		ctrlPub: ticket.CtrlPub,
		conn:    conn,
		enc:     json.NewEncoder(conn),
	}
	if err := ag.send(AgentControlMsg{Type: "ack", Ts: reg.ConnectedAt}); err != nil {
		return
	}
	h.registerAgent(ticket.CtrlPub, ag)
	defer h.unregisterAgent(ticket.CtrlPub, reg.NodeID, ag)

	for {
		deadline := time.Now().Add(65 * time.Second)
		if reg.ExpiresAt > 0 && time.UnixMilli(reg.ExpiresAt).Before(deadline) {
			deadline = time.UnixMilli(reg.ExpiresAt)
		}
		_ = conn.SetReadDeadline(deadline)
		if !sc.Scan() {
			return
		}
		var msg AgentControlMsg
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			return
		}
		if msg.Type == "ping" {
			if err := ag.send(AgentControlMsg{Type: "pong", Ts: time.Now().UnixMilli()}); err != nil {
				return
			}
		}
	}
}

func parseEndpointPubIdentity(pub ed25519.PublicKey) (FabricKey, error) {
	if len(pub) != ed25519.PublicKeySize {
		return FabricKey{}, errors.New("bad pubkey")
	}
	pubHex := hex.EncodeToString(pub)
	sum := sha256Sum(pub)
	return FabricKey{
		Pub:         pub,
		PubHex:      pubHex,
		PublicKeyID: "pk_" + pubHex,
		NodeID:      "nd_" + hex.EncodeToString(sum[:8]),
	}, nil
}

// Client helpers for Controller & Endpoint to talk to a V2 Gateway Hub:

// ListGatewayAgents queries GET /v2/agents on a Gateway using Controller's FabricKey.
func ListGatewayAgents(ctx context.Context, gatewayURL string, ctrlKey FabricKey) ([]AgentView, int64, error) {
	client, base, err := HTTPClient(normalizeHTTPURL(gatewayURL), 10*time.Second)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v2/agents", nil)
	if err != nil {
		return nil, 0, err
	}
	pub, ts, sig := SignControllerAuth(ctrlKey, "list_agents")
	req.Header.Set("X-Magterm-Ctrl-Pub", pub)
	req.Header.Set("X-Magterm-Ts", ts)
	req.Header.Set("X-Magterm-Sig", sig)
	t0 := time.Now()
	resp, err := client.Do(req)
	rtt := time.Since(t0).Milliseconds()
	if err != nil {
		return nil, rtt, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, rtt, fmt.Errorf("gateway HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out []AgentView
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, rtt, err
	}
	return out, rtt, nil
}

// RevokeGatewayAgent tells the Gateway to immediately disconnect & revoke target NodeID.
func RevokeGatewayAgent(ctx context.Context, gatewayURL string, ctrlKey FabricKey, nodeID string) error {
	client, base, err := HTTPClient(normalizeHTTPURL(gatewayURL), 10*time.Second)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v2/revoke-agent", nil)
	if err != nil {
		return err
	}
	pub, ts, sig := SignControllerAuth(ctrlKey, "revoke:"+nodeID)
	req.Header.Set("X-Magterm-Ctrl-Pub", pub)
	req.Header.Set("X-Magterm-Target", nodeID)
	req.Header.Set("X-Magterm-Ts", ts)
	req.Header.Set("X-Magterm-Sig", sig)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("relay revoke HTTP %d", resp.StatusCode)
	}
	var ack struct {
		Revoked bool `json:"revoked"`
	}
	if e := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&ack); e != nil || !ack.Revoked {
		return errors.New("relay did not acknowledge revoke")
	}
	return nil
}

// DialAgentE2EE opens an on-demand TLS 1.3 E2EE stream from Controller -> Gateway -> Endpoint.
func DialAgentE2EE(ctx context.Context, gatewayURL string, ctrlKey FabricKey, nodeID, expectedEPPubID string) (net.Conn, int64, error) {
	pub, ts, sig := SignControllerAuth(ctrlKey, "bridge:"+nodeID)
	rawConn, err := dialUpgradeWithHeaders(ctx, gatewayURL, "/v2/bridge", "magterm-bridge", map[string]string{
		"X-Magterm-Role":     "controller",
		"X-Magterm-Ctrl-Pub": pub,
		"X-Magterm-Target":   nodeID,
		"X-Magterm-Ts":       ts,
		"X-Magterm-Sig":      sig,
	})
	if err != nil {
		return nil, 0, err
	}
	return DialAgentE2EEWithIdentity(ctx, gatewayURL, ctrlKey, Identity{}, nodeID, expectedEPPubID, rawConn)
}

func DialAgentE2EEWithTLS(ctx context.Context, gatewayURL string, ctrlKey FabricKey, ctrlTLS Identity, nodeID, expectedEPPubID string) (net.Conn, int64, error) {
	pub, ts, sig := SignControllerAuth(ctrlKey, "bridge:"+nodeID)
	rawConn, err := dialUpgradeWithHeaders(ctx, gatewayURL, "/v2/bridge", "magterm-bridge", map[string]string{
		"X-Magterm-Role":     "controller",
		"X-Magterm-Ctrl-Pub": pub,
		"X-Magterm-Target":   nodeID,
		"X-Magterm-Ts":       ts,
		"X-Magterm-Sig":      sig,
	})
	if err != nil {
		return nil, 0, err
	}
	return DialAgentE2EEWithIdentity(ctx, gatewayURL, ctrlKey, ctrlTLS, nodeID, expectedEPPubID, rawConn)
}

func DialAgentE2EEWithIdentity(_ context.Context, _ string, ctrlKey FabricKey, ctrlID Identity, _ string, expectedEPPubID string, rawConn net.Conn) (net.Conn, int64, error) {
	var err error
	if len(ctrlID.Cert.Certificate) == 0 {
		ctrlID, err = ctrlKey.TLSIdentity("magterm-controller")
		if err != nil {
			_ = rawConn.Close()
			return nil, 0, err
		}
	}
	t0 := time.Now()
	_ = rawConn.SetDeadline(time.Now().Add(6 * time.Second))
	e2eeConn, err := WrapClientE2EE(rawConn, ctrlID, expectedEPPubID)
	if err != nil {
		return nil, 0, err
	}
	_ = e2eeConn.SetDeadline(time.Time{})
	rtt := time.Since(t0).Milliseconds()
	if rtt <= 0 {
		rtt = 1
	}
	return e2eeConn, rtt, nil
}

// RunPersistentAgent maintains a persistent, auto-reconnecting outbound control
// connection from an Endpoint (inside NAT) to the Public Gateway, spawning
// mutually-pinned TLS 1.3 E2EE stream handlers whenever the Controller connects.
func RunPersistentAgent(
	ctx context.Context,
	epKey FabricKey,
	encodedTicket string,
	displayName string,
	hostname string,
	osName, archName string,
	expiresAt time.Time,
	serveStream func(context.Context, net.Conn) error,
	onRevoke func(),
) error {
	ticket, err := ParseAndVerifyJoinTicket(encodedTicket, false)
	if err != nil {
		return err
	}
	ctrlExpectedPin := "pk_" + strings.ToLower(ticket.CtrlPub)

	if ticket.Mode == "enroll" || ticket.Mode == "assist" {
		signedExpiry := time.Unix(ticket.ExpiresAt, 0)
		if expiresAt.IsZero() || signedExpiry.Before(expiresAt) || ticket.Mode == "enroll" {
			expiresAt = signedExpiry
		}
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, expiresAt)
		defer stop()
	}
	var expMs int64
	if !expiresAt.IsZero() {
		expMs = expiresAt.UnixMilli()
	}

	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !expiresAt.IsZero() && !time.Now().Before(expiresAt) {
			if onRevoke != nil {
				onRevoke()
			}
			return nil
		}

		dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		conn, dErr := dialUpgradeWithHeaders(dialCtx, ticket.Gateway, "/v2/agent", "magterm-agent", nil)
		cancel()
		if dErr != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
				if backoff < 8*time.Second {
					backoff *= 2
				}
				continue
			}
		}

		reg := AgentRegistration{
			NodeID:    epKey.NodeID,
			Name:      strings.TrimSpace(displayName),
			Hostname:  hostname,
			OS:        osName,
			Arch:      archName,
			Mode:      ticket.Mode,
			EPPubHex:  epKey.PubHex,
			Ticket:    encodedTicket,
			ExpiresAt: expMs,
		}
		revoked, sessionErr := runSingleAgentControlSession(ctx, conn, epKey, ticket.Gateway, ctrlExpectedPin, reg, serveStream)
		_ = conn.Close()
		if revoked {
			if onRevoke != nil {
				onRevoke()
			}
			return nil
		}
		if sessionErr == nil {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
			if backoff < 8*time.Second {
				backoff *= 2
			}
		}
	}
}

func runSingleAgentControlSession(
	ctx context.Context,
	conn net.Conn,
	epKey FabricKey,
	gatewayURL string,
	ctrlExpectedPin string,
	reg AgentRegistration,
	serveStream func(context.Context, net.Conn) error,
) (revoked bool, err error) {
	enc := json.NewEncoder(conn)
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 512*1024)
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if !sc.Scan() {
		return false, errors.New("missing gateway challenge")
	}
	var challenge AgentControlMsg
	if json.Unmarshal(sc.Bytes(), &challenge) != nil || challenge.Type != "challenge" || len(challenge.StreamID) != 64 {
		return false, errors.New("invalid gateway challenge")
	}
	ticket, e := ParseAndVerifyJoinTicket(reg.Ticket, false)
	if e != nil {
		return false, e
	}
	reg.ProofSig = hex.EncodeToString(ed25519.Sign(epKey.Priv, []byte("mtagent-v1|"+ticket.CtrlPub+"|"+reg.NodeID+"|"+ticket.Sig+"|"+challenge.StreamID)))
	if e = enc.Encode(reg); e != nil {
		return false, e
	}
	if !sc.Scan() {
		return false, errors.New("gateway closed before ack")
	}
	_ = conn.SetDeadline(time.Time{})
	var ack AgentControlMsg
	if uErr := json.Unmarshal(sc.Bytes(), &ack); uErr != nil {
		return false, uErr
	}
	if ack.Error != "" {
		if strings.Contains(ack.Error, "expired") || strings.Contains(ack.Error, "failed") {
			return true, errors.New(ack.Error)
		}
		return false, errors.New(ack.Error)
	}

	done := make(chan struct{})
	defer close(done)

	// Heartbeat goroutine (20s ping) + context cancellation watcher
	var writeMu sync.Mutex
	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-done:
				return
			case <-ticker.C:
				writeMu.Lock()
				_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				_ = enc.Encode(AgentControlMsg{Type: "ping", Ts: time.Now().UnixMilli()})
				_ = conn.SetWriteDeadline(time.Time{})
				writeMu.Unlock()
			}
		}
	}()

	streams := make(chan struct{}, 16)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(50 * time.Second))
		if !sc.Scan() {
			return false, sc.Err()
		}
		var msg AgentControlMsg
		if uErr := json.Unmarshal(sc.Bytes(), &msg); uErr != nil {
			return false, uErr
		}
		switch msg.Type {
		case "revoke":
			return true, nil
		case "open_stream":
			select {
			case streams <- struct{}{}:
			default:
				continue
			}
			streamID := msg.StreamID
			go func(sid string) {
				defer func() { <-streams }()
				dCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
				rawStream, dErr := dialUpgradeWithHeaders(dCtx, gatewayURL, "/v2/bridge", "magterm-bridge", map[string]string{
					"X-Magterm-Role":   "endpoint",
					"X-Magterm-Stream": sid,
				})
				cancel()
				if dErr != nil {
					return
				}
				selfID, idErr := epKey.TLSIdentity("magterm-endpoint")
				if idErr != nil {
					_ = rawStream.Close()
					return
				}
				_ = rawStream.SetDeadline(time.Now().Add(6 * time.Second))
				e2eeConn, eErr := WrapServerE2EE(rawStream, selfID, ctrlExpectedPin)
				if eErr != nil {
					return
				}
				_ = e2eeConn.SetDeadline(time.Time{})
				defer e2eeConn.Close()
				_ = serveStream(ctx, e2eeConn)
			}(streamID)
		}
	}
}

// RunUniversalAgent connects an Endpoint using a universal P-256 + token-bound JoinTicket.
func RunUniversalAgent(
	ctx context.Context,
	nodeID string,
	tokenHex string,
	selfTLS Identity,
	ctrlExpectedFP string,
	encodedTicket string,
	displayName, hostname, osName, archName string,
	serveStream func(context.Context, net.Conn) error,
	onRevoke func(),
) error {
	ticket, err := ParseAndVerifyJoinTicket(encodedTicket, false)
	if err != nil {
		return err
	}
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		conn, dErr := dialUpgradeWithHeaders(dialCtx, ticket.Gateway, "/v2/agent", "magterm-agent", nil)
		cancel()
		if dErr != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
				if backoff < 8*time.Second {
					backoff *= 2
				}
				continue
			}
		}
		enc := json.NewEncoder(conn)
		sc := bufio.NewScanner(conn)
		sc.Buffer(make([]byte, 64*1024), 512*1024)
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		if !sc.Scan() {
			_ = conn.Close()
			continue
		}
		reg := AgentRegistration{
			NodeID:   nodeID,
			Name:     displayName,
			Hostname: hostname,
			OS:       osName,
			Arch:     archName,
			Mode:     ticket.Mode,
			Ticket:   encodedTicket,
			ProofSig: tokenHex,
		}
		_ = enc.Encode(reg)
		if !sc.Scan() {
			_ = conn.Close()
			continue
		}
		_ = conn.SetDeadline(time.Time{})
		var ack AgentControlMsg
		if json.Unmarshal(sc.Bytes(), &ack) != nil || ack.Error != "" {
			_ = conn.Close()
			if strings.Contains(ack.Error, "invalid") || strings.Contains(ack.Error, "expired") {
				if onRevoke != nil {
					onRevoke()
				}
				return errors.New(ack.Error)
			}
			time.Sleep(backoff)
			continue
		}
		backoff = time.Second
		done := make(chan struct{})
		var writeMu sync.Mutex
		go func() {
			ticker := time.NewTicker(20 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					_ = conn.Close()
					return
				case <-done:
					return
				case <-ticker.C:
					writeMu.Lock()
					_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
					_ = enc.Encode(AgentControlMsg{Type: "ping", Ts: time.Now().UnixMilli()})
					_ = conn.SetWriteDeadline(time.Time{})
					writeMu.Unlock()
				}
			}
		}()
		revoked := false
		for {
			_ = conn.SetReadDeadline(time.Now().Add(50 * time.Second))
			if !sc.Scan() {
				break
			}
			var msg AgentControlMsg
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				break
			}
			if msg.Type == "revoke" {
				revoked = true
				break
			}
			if msg.Type == "open_stream" {
				go func(sid string) {
					dCtx, c := context.WithTimeout(ctx, 12*time.Second)
					rawStream, err := dialUpgradeWithHeaders(dCtx, ticket.Gateway, "/v2/bridge", "magterm-bridge", map[string]string{
						"X-Magterm-Role":   "endpoint",
						"X-Magterm-Stream": sid,
					})
					c()
					if err != nil {
						return
					}
					_ = rawStream.SetDeadline(time.Now().Add(6 * time.Second))
					e2eeConn, err := WrapServerE2EE(rawStream, selfTLS, ctrlExpectedFP)
					if err != nil {
						return
					}
					_ = e2eeConn.SetDeadline(time.Time{})
					defer e2eeConn.Close()
					_ = serveStream(ctx, e2eeConn)
				}(msg.StreamID)
			}
		}
		close(done)
		_ = conn.Close()
		if revoked {
			if onRevoke != nil {
				onRevoke()
			}
			return nil
		}
	}
}

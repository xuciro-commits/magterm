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
	"strconv"
	"strings"
	"sync"
	"time"
)

// AgentRegistration is the public routing metadata announced by an outbound
// Endpoint over its persistent /v2/agent control channel.
type AgentRegistration struct {
	NodeID      string      `json:"node_id"`
	Name        string      `json:"name"`
	Hostname    string      `json:"hostname"`
	OS          string      `json:"os"`
	Arch        string      `json:"arch"`
	Mode        string      `json:"mode"` // "owned" | "assist" | "enroll"
	EPPubHex    string      `json:"ep_pub,omitempty"`
	EPPubKeyID  string      `json:"ep_pub_id,omitempty"` // "pk_<hex>" or "sfp_<hex>"
	TLSCertFP   string      `json:"tls_fp,omitempty"`    // optional "sfp_<64 hex>" for magpiper script runtime
	Ticket      string      `json:"ticket"`
	ExpiresAt   int64       `json:"expires_at,omitempty"` // unix ms (0 = no lease expiry)
	ConnectedAt int64       `json:"connected_at"`
	ProofSig    string      `json:"proof_sig"`
	Candidates  *Candidates `json:"candidates,omitempty"`
}

type AgentControlMsg struct {
	Type     string `json:"type"` // "challenge" | "ping" | "pong" | "open_stream" | "revoke" | "ack" | "bye"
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
	return a.sendLocked(msg)
}

func (a *liveAgent) sendLocked(msg AgentControlMsg) error {
	_ = a.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := a.enc.Encode(msg)
	_ = a.conn.SetWriteDeadline(time.Time{})
	return err
}

// AgentView is returned to an authenticated Controller querying GET /v2/agents or /v2/agents-watch.
type AgentView struct {
	NodeID      string      `json:"node_id"`
	Name        string      `json:"name"`
	Hostname    string      `json:"hostname"`
	OS          string      `json:"os"`
	Arch        string      `json:"arch"`
	Mode        string      `json:"mode"`
	EPPubKeyID  string      `json:"ep_pub_id"`
	ExpiresAt   int64       `json:"expires_at,omitempty"`
	ConnectedAt int64       `json:"connected_at"`
	Candidates  *Candidates `json:"candidates,omitempty"`
}

func headerAny(r *http.Request, suffix string) string {
	if v := strings.TrimSpace(r.Header.Get("X-Magterm-" + suffix)); v != "" {
		return v
	}
	return strings.TrimSpace(r.Header.Get("X-Magpiper-" + suffix))
}

func verifyCtrlReq(r *http.Request, action string) (string, error) {
	if sig := strings.TrimSpace(r.Header.Get("X-Magterm-Sig")); sig != "" {
		pub := strings.TrimSpace(r.Header.Get("X-Magterm-Ctrl-Pub"))
		ts := strings.TrimSpace(r.Header.Get("X-Magterm-Ts"))
		if err := VerifyControllerAuth(pub, ts, sig, action); err == nil {
			return pub, nil
		}
	}
	pub := strings.TrimSpace(r.Header.Get("X-Magpiper-Ctrl-Pub"))
	ts := strings.TrimSpace(r.Header.Get("X-Magpiper-Ts"))
	sig := strings.TrimSpace(r.Header.Get("X-Magpiper-Sig"))
	if sig != "" {
		if err := VerifyControllerAuth(pub, ts, sig, action); err == nil {
			return pub, nil
		}
	}
	// Final fallback if mixed headers were provided
	pub = headerAny(r, "Ctrl-Pub")
	ts = headerAny(r, "Ts")
	sig = headerAny(r, "Sig")
	if err := VerifyControllerAuth(pub, ts, sig, action); err != nil {
		return "", err
	}
	return pub, nil
}

func (h *Hub) ensureV2() {
	if h.agents == nil {
		h.agents = make(map[string]map[string]*liveAgent)
	}
	if h.revoked == nil {
		h.revoked = make(map[string]map[string]int64)
	}
	if h.v2Notify == nil {
		h.v2Notify = make(chan struct{})
	}
	if h.v2Rev == 0 {
		h.v2Rev = 1
	}
}

func (h *Hub) bumpV2RevLocked() {
	h.ensureV2()
	h.v2Rev++
	close(h.v2Notify)
	h.v2Notify = make(chan struct{})
}

func (h *Hub) snapshotV2Rev() (uint64, chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ensureV2()
	return h.v2Rev, h.v2Notify
}

func (h *Hub) markAgentRevoked(ctrlPub, nodeID string) {
	if ctrlPub == "" || nodeID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ensureV2()
	m, ok := h.revoked[ctrlPub]
	if !ok {
		m = make(map[string]int64)
		h.revoked[ctrlPub] = m
	}
	if len(m) > 4096 {
		cutoff := time.Now().Add(-7 * 24 * time.Hour).Unix()
		for k, ts := range m {
			if ts < cutoff {
				delete(m, k)
			}
		}
	}
	m[nodeID] = time.Now().Unix()
}

func (h *Hub) popAgentRevoked(ctrlPub, nodeID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.revoked == nil {
		return false
	}
	if m, ok := h.revoked[ctrlPub]; ok {
		if _, rev := m[nodeID]; rev {
			delete(m, nodeID)
			return true
		}
	}
	return false
}

func (h *Hub) clearAgentRevoked(ctrlPub, nodeID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m, ok := h.revoked[ctrlPub]; ok {
		delete(m, nodeID)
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
	h.bumpV2RevLocked()
	h.mu.Unlock()
}

func (h *Hub) unregisterAgent(ctrlPub, nodeID string, target *liveAgent) {
	h.mu.Lock()
	changed := false
	if byNode, ok := h.agents[ctrlPub]; ok {
		if cur, ok2 := byNode[nodeID]; ok2 && (target == nil || cur == target) {
			delete(byNode, nodeID)
			changed = true
		}
		if len(byNode) == 0 {
			delete(h.agents, ctrlPub)
		}
	}
	if changed {
		h.bumpV2RevLocked()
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
			Candidates:  ag.info.Candidates,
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
	// 1. Persistent Outbound Control Channel from Endpoint -> Gateway (magterm-agent & magpiper-agent)
	mux.HandleFunc("GET /v2/agent", func(w http.ResponseWriter, r *http.Request) {
		up := strings.ToLower(strings.TrimSpace(r.Header.Get("Upgrade")))
		withChallenge := up != "magpiper-agent"
		proto := "magterm-agent"
		if !withChallenge {
			proto = "magpiper-agent"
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
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + proto + "\r\nConnection: Upgrade\r\n\r\n")
		if rw.Flush() != nil {
			_ = conn.Close()
			return
		}
		go h.serveAgentControl(conn, rw.Reader, withChallenge)
	})

	// 2. Authenticated Controller Discovery: list online Endpoints under this Controller's FabricKey
	mux.HandleFunc("GET /v2/agents", func(w http.ResponseWriter, r *http.Request) {
		ctrlPub, err := verifyCtrlReq(r, "list_agents")
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(h.listAgents(ctrlPub))
	})

	// 2b. Event-Driven Long-Poll Watch: wakes Controller in 0ms when any Endpoint connects, disconnects, or is revoked
	mux.HandleFunc("GET /v2/agents-watch", func(w http.ResponseWriter, r *http.Request) {
		ctrlPub, err := verifyCtrlReq(r, "list_agents")
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		sinceRev, _ := strconv.ParseUint(r.URL.Query().Get("since_rev"), 10, 64)
		waitMs, _ := strconv.Atoi(r.URL.Query().Get("wait_ms"))
		if waitMs > 30000 {
			waitMs = 30000
		}
		curRev, ch := h.snapshotV2Rev()
		if sinceRev != 0 && curRev == sinceRev && waitMs > 0 {
			timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
			select {
			case <-ch:
				timer.Stop()
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return
			}
			curRev, _ = h.snapshotV2Rev()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"rev":    curRev,
			"agents": h.listAgents(ctrlPub),
		})
	})

	// 3. Authenticated Controller Revoke: immediately disconnect & block target Endpoint
	mux.HandleFunc("POST /v2/revoke-agent", func(w http.ResponseWriter, r *http.Request) {
		target := headerAny(r, "Target")
		ctrlPub, err := verifyCtrlReq(r, "revoke:"+target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		h.markAgentRevoked(ctrlPub, target)
		if ag, ok := h.getAgent(ctrlPub, target); ok {
			h.unregisterAgent(ctrlPub, target, ag)
			_ = ag.send(AgentControlMsg{Type: "revoke", Ts: time.Now().UnixMilli()})
			_ = ag.conn.Close()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "revoked": true})
	})

	// 4. On-Demand E2EE Stream Bridge (magterm-bridge & magpiper-bridge)
	mux.HandleFunc("GET /v2/bridge", func(w http.ResponseWriter, r *http.Request) {
		role := headerAny(r, "Role")
		proto := "magterm-bridge"
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "magpiper-bridge") {
			proto = "magpiper-bridge"
		}
		switch role {
		case "controller":
			target := headerAny(r, "Target")
			ctrlPub, err := verifyCtrlReq(r, "bridge:"+target)
			if err != nil {
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
			ag, ok := h.getAgent(ctrlPub, target)
			if !ok {
				http.Error(w, "endpoint offline", http.StatusBadGateway)
				return
			}
			randPart, err := randHex(16)
			if err != nil {
				http.Error(w, "entropy error", http.StatusInternalServerError)
				return
			}
			streamID := "st_" + randPart
			if err := ag.send(AgentControlMsg{Type: "open_stream", StreamID: streamID, Ts: time.Now().UnixMilli()}); err != nil {
				h.unregisterAgent(ctrlPub, target, ag)
				_ = ag.conn.Close()
				http.Error(w, "endpoint unreachable", http.StatusBadGateway)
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
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + proto + "\r\nConnection: Upgrade\r\n\r\n")
			if rw.Flush() != nil {
				_ = conn.Close()
				return
			}
			var wrapped net.Conn = conn
			if rw.Reader.Buffered() > 0 {
				wrapped = &bufferedConn{Conn: conn, r: rw.Reader}
			}
			ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
			defer cancel()
			_ = h.Pair(ctx, streamID, "controller", wrapped)

		case "endpoint":
			streamID := headerAny(r, "Stream")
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
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + proto + "\r\nConnection: Upgrade\r\n\r\n")
			if rw.Flush() != nil {
				_ = conn.Close()
				return
			}
			var wrapped net.Conn = conn
			if rw.Reader.Buffered() > 0 {
				wrapped = &bufferedConn{Conn: conn, r: rw.Reader}
			}
			ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
			defer cancel()
			_ = h.Pair(ctx, streamID, "endpoint", wrapped)

		default:
			http.Error(w, "invalid bridge role", http.StatusBadRequest)
		}
	})
}

func (h *Hub) serveAgentControl(conn net.Conn, r io.Reader, withChallenge bool) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	if r == nil {
		r = conn
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 512*1024)

	var challenge string
	if withChallenge {
		var e error
		challenge, e = randHex(32)
		if e != nil {
			return
		}
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if json.NewEncoder(conn).Encode(AgentControlMsg{Type: "challenge", StreamID: challenge}) != nil {
			return
		}
		_ = conn.SetWriteDeadline(time.Time{})
	}

	if !sc.Scan() {
		return
	}
	var reg AgentRegistration
	if err := json.Unmarshal(sc.Bytes(), &reg); err != nil {
		_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "invalid registration json"})
		return
	}
	ticket, err := ParseAndVerifyJoinTicket(reg.Ticket, false)
	if err != nil {
		_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "ticket verification failed: " + err.Error()})
		return
	}
	if ticket.Mode == "assist" && reg.ExpiresAt > 0 && time.Now().UnixMilli() >= reg.ExpiresAt {
		_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "assist lease expired"})
		return
	}

	if strings.HasPrefix(ticket.EndpointPub, "sh_") {
		// Magterm bound token-hash proof
		wantHash := strings.TrimPrefix(ticket.EndpointPub, "sh_")
		wantNodeID := "nd_" + wantHash[:16]
		secretBytes, err := hex.DecodeString(strings.TrimSpace(reg.ProofSig))
		sum := sha256Sum(secretBytes)
		gotHash := hex.EncodeToString(sum[:])
		if err != nil || len(secretBytes) != 32 || reg.NodeID != wantNodeID || subtle.ConstantTimeCompare([]byte(gotHash), []byte(wantHash)) != 1 {
			_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "endpoint token proof invalid"})
			return
		}
		reg.EPPubKeyID = "pk_" + strings.ToLower(reg.EPPubHex)
	} else if ticket.EndpointPub != "" {
		// Magterm bound Ed25519 challenge-response proof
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
		okSig := false
		if err == nil && len(proofBytes) == ed25519.SignatureSize {
			if challenge != "" && ed25519.Verify(ed25519.PublicKey(epPubBytes), []byte("mtagent-v1|"+ticket.CtrlPub+"|"+reg.NodeID+"|"+ticket.Sig+"|"+challenge), proofBytes) {
				okSig = true
			} else if ed25519.Verify(ed25519.PublicKey(epPubBytes), []byte("mpagent-v1|"+ticket.CtrlPub+"|"+reg.NodeID+"|"+ticket.Sig), proofBytes) {
				okSig = true
			}
		}
		if !okSig {
			_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "endpoint proof signature invalid"})
			return
		}
		reg.EPPubKeyID = "pk_" + strings.ToLower(reg.EPPubHex)
		// Explicit fresh bound ticket re-authorizes a previously deleted node ID
		h.clearAgentRevoked(ticket.CtrlPub, reg.NodeID)
	} else {
		// Magpiper / Universal mpjoin_ Ed25519 proof (native + sfp_ script runtime)
		epPubBytes, err := hex.DecodeString(strings.TrimSpace(reg.EPPubHex))
		if err != nil || len(epPubBytes) != ed25519.PublicKeySize {
			_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "invalid endpoint pubkey"})
			return
		}
		epKey, err := parseEndpointPubIdentity(epPubBytes)
		if err != nil || epKey.NodeID != reg.NodeID {
			_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "endpoint node_id mismatch"})
			return
		}
		tlsFP := strings.ToLower(strings.TrimSpace(reg.TLSCertFP))
		proofInput := "mpagent-v1|" + ticket.CtrlPub + "|" + reg.NodeID + "|" + ticket.Sig
		if tlsFP != "" {
			if !strings.HasPrefix(tlsFP, "sfp_") || len(tlsFP) != 68 {
				_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "invalid tls_fp format"})
				return
			}
			if _, fErr := hex.DecodeString(tlsFP[4:]); fErr != nil {
				_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "invalid tls_fp hex"})
				return
			}
			proofInput += "|" + tlsFP
		}
		proofBytes, err := hex.DecodeString(strings.TrimSpace(reg.ProofSig))
		if err != nil || len(proofBytes) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(epPubBytes), []byte(proofInput), proofBytes) {
			_ = json.NewEncoder(conn).Encode(AgentControlMsg{Type: "ack", Error: "endpoint proof signature invalid"})
			return
		}
		if tlsFP != "" {
			reg.EPPubKeyID = tlsFP
		} else {
			reg.EPPubKeyID = "pk_" + strings.ToLower(reg.EPPubHex)
		}
	}

	if ticket.Mode == "enroll" || ticket.Mode == "assist" {
		signedExpiry := ticket.ExpiresAt * 1000
		if signedExpiry > 0 && (reg.ExpiresAt == 0 || signedExpiry < reg.ExpiresAt || ticket.Mode == "enroll") {
			reg.ExpiresAt = signedExpiry
		}
	}
	reg.Mode = ticket.Mode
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
	if h.popAgentRevoked(ticket.CtrlPub, reg.NodeID) {
		_ = ag.send(AgentControlMsg{Type: "ack", Error: "endpoint revoked by controller"})
		return
	}
	// Publish before acknowledging registration. Hold the writer lock so
	// a concurrent open_stream or revoke cannot precede the initial ACK.
	ag.encMu.Lock()
	h.registerAgent(ticket.CtrlPub, ag)
	defer h.unregisterAgent(ticket.CtrlPub, reg.NodeID, ag)
	err = ag.sendLocked(AgentControlMsg{Type: "ack", Ts: reg.ConnectedAt})
	ag.encMu.Unlock()
	if err != nil {
		return
	}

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
		if msg.Type == "bye" {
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

// ListGatewayAgents queries GET /v2/agents with dual magterm/magpiper headers.
func ListGatewayAgents(ctx context.Context, gatewayURL string, ctrlKey FabricKey) ([]AgentView, int64, error) {
	client, base, err := HTTPClient(normalizeHTTPURL(gatewayURL), 10*time.Second)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v2/agents", nil)
	if err != nil {
		return nil, 0, err
	}
	SetDualControllerHeaders(req, ctrlKey, "list_agents", "")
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

// WatchGatewayAgents performs an authenticated 0ms event-driven long-poll on GET /v2/agents-watch,
// returning immediately when the relay's agent revision differs from sinceRev.
func WatchGatewayAgents(ctx context.Context, gatewayURL string, ctrlKey FabricKey, sinceRev uint64, waitMs int) ([]AgentView, uint64, int64, error) {
	timeout := time.Duration(waitMs)*time.Millisecond + 10*time.Second
	if timeout < 15*time.Second {
		timeout = 15 * time.Second
	}
	client, base, err := HTTPClient(normalizeHTTPURL(gatewayURL), timeout)
	if err != nil {
		return nil, 0, 0, err
	}
	u := fmt.Sprintf("%s/v2/agents-watch?since_rev=%d&wait_ms=%d", base, sinceRev, waitMs)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, 0, err
	}
	SetDualControllerHeaders(req, ctrlKey, "list_agents", "")
	t0 := time.Now()
	resp, err := client.Do(req)
	rtt := time.Since(t0).Milliseconds()
	if err != nil {
		return nil, 0, rtt, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		agents, r2, lErr := ListGatewayAgents(ctx, gatewayURL, ctrlKey)
		return agents, 0, r2, lErr
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, 0, rtt, fmt.Errorf("gateway HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var payload struct {
		Rev    uint64      `json:"rev"`
		Agents []AgentView `json:"agents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, 0, rtt, err
	}
	return payload.Agents, payload.Rev, rtt, nil
}

// RevokeGatewayAgent tells the Relay to immediately disconnect & revoke target NodeID.
func RevokeGatewayAgent(ctx context.Context, gatewayURL string, ctrlKey FabricKey, nodeID string) error {
	client, base, err := HTTPClient(normalizeHTTPURL(gatewayURL), 10*time.Second)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v2/revoke-agent", nil)
	if err != nil {
		return err
	}
	SetDualControllerHeaders(req, ctrlKey, "revoke:"+nodeID, nodeID)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("relay revoke HTTP %d", resp.StatusCode)
	}
	var ack struct {
		Status  string `json:"status"`
		Revoked bool   `json:"revoked"`
	}
	if e := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&ack); e != nil || (!ack.Revoked && ack.Status != "ok") {
		return errors.New("relay did not acknowledge revoke")
	}
	return nil
}

// DialAgentE2EE opens an on-demand TLS E2EE stream from Controller -> Relay -> Endpoint.
func DialAgentE2EE(ctx context.Context, gatewayURL string, ctrlKey FabricKey, nodeID, expectedEPPubID string) (net.Conn, int64, error) {
	return DialAgentE2EEWithTLS(ctx, gatewayURL, ctrlKey, Identity{}, nodeID, expectedEPPubID)
}

func DialAgentE2EEWithTLS(ctx context.Context, gatewayURL string, ctrlKey FabricKey, ctrlTLS Identity, nodeID, expectedEPPubID string) (net.Conn, int64, error) {
	hdrs := DualControllerHeaders(ctrlKey, "bridge:"+nodeID, nodeID, "controller")
	rawConn, err := dialUpgradeWithHeaders(ctx, gatewayURL, "/v2/bridge", "magpiper-bridge", hdrs)
	if err != nil {
		return nil, 0, err
	}
	return DialAgentE2EEWithIdentity(ctx, gatewayURL, ctrlKey, ctrlTLS, nodeID, expectedEPPubID, rawConn)
}

func DialAgentE2EEWithIdentity(ctx context.Context, _ string, ctrlKey FabricKey, ctrlID Identity, nodeID, expectedEPPubID string, rawConn net.Conn) (net.Conn, int64, error) {
	t0 := time.Now()
	stop := context.AfterFunc(ctx, func() { rawConn.Close() })
	defer stop()
	if err := ctx.Err(); err != nil {
		rawConn.Close()
		return nil, 0, err
	}
	if strings.HasPrefix(expectedEPPubID, "sfp_") {
		_ = rawConn.SetDeadline(time.Now().Add(8 * time.Second))
		e2eeConn, sErr := WrapScriptClientE2EE(rawConn, expectedEPPubID)
		if sErr != nil {
			return nil, 0, sErr
		}
		tsNow := strconv.FormatInt(time.Now().Unix(), 10)
		authMsg := []byte("mpbridge-v1|" + expectedEPPubID + "|" + nodeID + "|" + tsNow)
		authSig := hex.EncodeToString(ed25519.Sign(ctrlKey.Priv, authMsg))
		frame, _ := json.Marshal(map[string]string{"type": "ctrl_auth", "ts": tsNow, "sig": authSig})
		_ = e2eeConn.SetDeadline(time.Now().Add(8 * time.Second))
		if _, wErr := e2eeConn.Write(append(frame, '\n')); wErr != nil {
			_ = e2eeConn.Close()
			return nil, 0, wErr
		}
		br := bufio.NewReader(e2eeConn)
		line, rErr := br.ReadBytes('\n')
		_ = e2eeConn.SetDeadline(time.Time{})
		if rErr != nil {
			_ = e2eeConn.Close()
			return nil, 0, rErr
		}
		var ack struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		}
		if uErr := json.Unmarshal(line, &ack); uErr != nil || !ack.OK {
			_ = e2eeConn.Close()
			if ack.Error != "" {
				return nil, 0, errors.New(ack.Error)
			}
			return nil, 0, errors.New("script endpoint auth rejected")
		}
		rtt := time.Since(t0).Milliseconds()
		if rtt <= 0 {
			rtt = 1
		}
		if br.Buffered() > 0 {
			return &bufferedConn{Conn: e2eeConn, r: br}, rtt, nil
		}
		return e2eeConn, rtt, nil
	}

	var err error
	if len(ctrlID.Cert.Certificate) == 0 {
		ctrlID, err = ctrlKey.TLSIdentity("magterm-controller")
		if err != nil {
			_ = rawConn.Close()
			return nil, 0, err
		}
	}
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

// RunPersistentAgent maintains an outbound Ed25519-authenticated control connection.
func RunPersistentAgent(
	ctx context.Context,
	epKey FabricKey,
	encodedTicket string,
	displayName, hostname, osName, archName string,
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

	useCompat := ticket.EndpointPub == ""
	proto := "magterm-agent"
	if useCompat {
		proto = "magpiper-agent"
	}

	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !expiresAt.IsZero() && time.Now().After(expiresAt) {
			return errors.New("temporary assistance lease expired")
		}

		dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		conn, dErr := dialUpgradeWithHeaders(dialCtx, ticket.Gateway, "/v2/agent", proto, nil)
		cancel()
		if dErr != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
				if backoff < 15*time.Second {
					backoff *= 2
				}
				continue
			}
		}

		reg := AgentRegistration{
			NodeID:    epKey.NodeID,
			Name:      displayName,
			Hostname:  hostname,
			OS:        osName,
			Arch:      archName,
			Mode:      ticket.Mode,
			EPPubHex:  epKey.PubHex,
			Ticket:    encodedTicket,
			ExpiresAt: expMs,
		}
		revoked, sessionErr := runSingleAgentControlSession(ctx, conn, epKey, ticket.Gateway, ctrlExpectedPin, reg, !useCompat, serveStream)
		_ = conn.Close()
		if revoked {
			if onRevoke != nil {
				onRevoke()
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if sessionErr == nil {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
			if backoff < 10*time.Second {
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
	withChallenge bool,
	serveStream func(context.Context, net.Conn) error,
) (revoked bool, err error) {
	enc := json.NewEncoder(conn)
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64*1024), 512*1024)
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	ticket, e := ParseAndVerifyJoinTicket(reg.Ticket, false)
	if e != nil {
		return false, e
	}
	if withChallenge {
		if !sc.Scan() {
			return false, errors.New("missing gateway challenge")
		}
		var challenge AgentControlMsg
		if json.Unmarshal(sc.Bytes(), &challenge) != nil || challenge.Type != "challenge" || len(challenge.StreamID) != 64 {
			return false, errors.New("invalid gateway challenge")
		}
		reg.ProofSig = hex.EncodeToString(ed25519.Sign(epKey.Priv, []byte("mtagent-v1|"+ticket.CtrlPub+"|"+reg.NodeID+"|"+ticket.Sig+"|"+challenge.StreamID)))
	} else {
		reg.ProofSig = hex.EncodeToString(ed25519.Sign(epKey.Priv, []byte("mpagent-v1|"+ticket.CtrlPub+"|"+reg.NodeID+"|"+ticket.Sig)))
	}
	selfID, e := epKey.TLSIdentity("magterm-endpoint")
	if e != nil {
		return false, e
	}
	candidates, stopDirect := directListener(ctx, reg.NodeID, selfID, ctrlExpectedPin, serveStream)
	defer stopDirect()
	reg.Candidates = candidates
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
		if strings.Contains(ack.Error, "expired") || strings.Contains(ack.Error, "failed") || strings.Contains(ack.Error, "revoked") {
			return true, errors.New(ack.Error)
		}
		return false, errors.New(ack.Error)
	}

	done := make(chan struct{})
	defer close(done)
	var writeMu sync.Mutex

	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				writeMu.Lock()
				_ = conn.SetWriteDeadline(time.Now().Add(400 * time.Millisecond))
				_ = enc.Encode(AgentControlMsg{Type: "bye", Ts: time.Now().UnixMilli()})
				writeMu.Unlock()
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
			return false, errors.New("control channel EOF")
		}
		var msg AgentControlMsg
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			return false, err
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
				rawStream, dErr := dialUpgradeWithHeaders(dCtx, gatewayURL, "/v2/bridge", "magpiper-bridge", map[string]string{
					"X-Magterm-Role":    "endpoint",
					"X-Magterm-Stream":  sid,
					"X-Magpiper-Role":   "endpoint",
					"X-Magpiper-Stream": sid,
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

// RunUniversalAgent connects an Endpoint using a universal P-256 identity + either
// dual-compatible mpagent-v1 proof (when epPubHex != "") or legacy sh_ token proof.
func RunUniversalAgent(
	ctx context.Context,
	nodeID string,
	epPubHex string,
	proofOrTokenHex string,
	selfTLS Identity,
	ctrlExpectedFP string,
	encodedTicket string,
	displayName, hostname, osName, archName string,
	serveStream func(context.Context, net.Conn) error,
	onRevoke func(),
	nearby ...NearbyOptions,
) error {
	ticket, err := ParseAndVerifyJoinTicket(encodedTicket, false)
	if err != nil {
		return err
	}
	useCompat := epPubHex != ""
	proto := "magterm-agent"
	if useCompat {
		proto = "magpiper-agent"
	}
	// Locally paired endpoints have a persisted owner lease independent of
	// relay availability. Start the authenticated direct listener before
	// attempting the optional relay. Other enrollment modes keep their
	// original relay-controlled lifetime.
	var independentCandidates *Candidates
	independent := len(nearby) > 0 && nearby[0].Independent
	if independent {
		var stop func()
		independentCandidates, stop = directListener(ctx, nodeID, selfTLS, ctrlExpectedFP, serveStream, nearby...)
		defer stop()
	}
	if ticket.Gateway == "" {
		if !independent {
			return errors.New("missing relay for non-local enrollment")
		}
		<-ctx.Done()
		return ctx.Err()
	}

	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		conn, dErr := dialUpgradeWithHeaders(dialCtx, ticket.Gateway, "/v2/agent", proto, nil)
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
		if !useCompat {
			if !sc.Scan() {
				_ = conn.Close()
				continue
			}
		}
		candidates, stopDirect := independentCandidates, func() {}
		if !independent {
			candidates, stopDirect = directListener(ctx, nodeID, selfTLS, ctrlExpectedFP, serveStream, nearby...)
		}
		reg := AgentRegistration{
			Candidates: candidates,
			NodeID:     nodeID,
			Name:       displayName,
			Hostname:   hostname,
			OS:         osName,
			Arch:       archName,
			Mode:       ticket.Mode,
			EPPubHex:   epPubHex,
			Ticket:     encodedTicket,
			ProofSig:   proofOrTokenHex,
		}
		_ = enc.Encode(reg)
		if !sc.Scan() {
			stopDirect()
			_ = conn.Close()
			continue
		}
		_ = conn.SetDeadline(time.Time{})
		var ack AgentControlMsg
		if json.Unmarshal(sc.Bytes(), &ack) != nil || ack.Error != "" {
			stopDirect()
			_ = conn.Close()
			if strings.Contains(ack.Error, "invalid") || strings.Contains(ack.Error, "expired") || strings.Contains(ack.Error, "revoked") {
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
					writeMu.Lock()
					_ = conn.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
					_ = enc.Encode(AgentControlMsg{Type: "bye", Ts: time.Now().UnixMilli()})
					writeMu.Unlock()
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
					rawStream, err := dialUpgradeWithHeaders(dCtx, ticket.Gateway, "/v2/bridge", "magpiper-bridge", map[string]string{
						"X-Magterm-Role":    "endpoint",
						"X-Magterm-Stream":  sid,
						"X-Magpiper-Role":   "endpoint",
						"X-Magpiper-Stream": sid,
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
		stopDirect()
		_ = conn.Close()
		if revoked {
			if onRevoke != nil {
				onRevoke()
			}
			return nil
		}
	}
}

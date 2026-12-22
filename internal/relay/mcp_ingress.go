package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

const (
	mcpMaxReqBytes  = 4 << 20
	mcpMaxRespBytes = 16 << 20
	mcpWarmSlots    = 2
	mcpWarmIdle     = 20 * time.Second
	mcpWarmRead     = 35 * time.Second
)

func MCPIngressID(ctrlPubHex string) string {
	norm := strings.ToLower(strings.TrimSpace(ctrlPubHex))
	sum := sha256.Sum256([]byte("magterm-mcp-ingress-v1:" + norm))
	return "in_" + hex.EncodeToString(sum[:10])
}

func PublicMCPBase(relayAddr string) string {
	u, _, err := ParseAddress(normalizeHTTPURL(relayAddr))
	if err != nil {
		raw, _, _ := strings.Cut(strings.TrimSpace(relayAddr), "#")
		return strings.TrimRight(raw, "/")
	}
	u.Fragment = ""
	u.RawQuery = ""
	return strings.TrimRight(u.String(), "/")
}

type mcpControlMsg struct {
	Type      string `json:"type"`
	IngressID string `json:"ingress_id,omitempty"`
	StreamID  string `json:"stream_id,omitempty"`
	SlotHash  string `json:"slot_hash,omitempty"`
	TTLS      int    `json:"ttl_s,omitempty"`
	Ts        int64  `json:"ts,omitempty"`
	Error     string `json:"error,omitempty"`
}

type mcpForwardReq struct {
	Method        string            `json:"method"`
	TargetPath    string            `json:"target_path,omitempty"`
	Token         string            `json:"token,omitempty"`
	RawQuery      string            `json:"raw_query,omitempty"`
	PublicOrigin  string            `json:"public_origin,omitempty"`
	IngressPrefix string            `json:"ingress_prefix,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	Body          []byte            `json:"body,omitempty"`
}

type mcpForwardResp struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    []byte            `json:"body,omitempty"`
}

type liveMCPIngress struct {
	ingressID string
	ctrlPub   string
	conn      net.Conn
	encMu     sync.Mutex
	enc       *json.Encoder
	warm      chan net.Conn // unbuffered ownership transfer; nil for legacy clients
	done      <-chan struct{}
}

func (li *liveMCPIngress) send(msg mcpControlMsg) error {
	li.encMu.Lock()
	defer li.encMu.Unlock()
	_ = li.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := li.enc.Encode(msg)
	_ = li.conn.SetWriteDeadline(time.Time{})
	return err
}

func (h *Hub) ensureMCP() {
	if h.mcpIngresses == nil {
		h.mcpIngresses = make(map[string][]*liveMCPIngress)
	}
	if h.mcpStreams == nil {
		h.mcpStreams = make(map[string]*pendingMCPStream)
	}
}

// A stream ticket is one-shot. Closing done on cancellation makes a late
// upgrade close its connection instead of leaking into an abandoned buffer.
type pendingMCPStream struct {
	conn chan net.Conn
	done chan struct{}
}

var errMCPStreamTimeout = errors.New("mcp ingress reverse stream timed out")

func (h *Hub) requestMCPStream(ctx context.Context, candidates []*liveMCPIngress, kind string) (net.Conn, error) {
	rh, err := randHex(12)
	if err != nil {
		return nil, err
	}
	sid := "mcps_" + rh
	pending := &pendingMCPStream{conn: make(chan net.Conn), done: make(chan struct{})}
	h.mu.Lock()
	h.ensureMCP()
	h.mcpStreams[sid] = pending
	h.mu.Unlock()
	defer func() {
		close(pending.done)
		h.mu.Lock()
		delete(h.mcpStreams, sid)
		h.mu.Unlock()
	}()
	var target *liveMCPIngress
	for i := len(candidates) - 1; i >= 0; i-- {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if candidates[i].send(mcpControlMsg{Type: kind, StreamID: sid}) == nil {
			target = candidates[i]
			break
		}
	}
	if target == nil {
		return nil, errors.New("mcp ingress unavailable")
	}
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	select {
	case conn := <-pending.conn:
		if ctx.Err() != nil {
			conn.Close()
			return nil, ctx.Err()
		}
		return conn, nil
	case <-timer.C:
		if kind == "open_mcp" && ctx.Err() == nil {
			_ = target.conn.Close()
		}
		return nil, errMCPStreamTimeout
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Each negotiated ingress owns two independent one-use warm stream slots.
// A ready connection carries no request data until it is handed to a single
// HTTP request. Idle streams expire before the client's read deadline; on
// saturation callers retain the legacy cold path, without retrying a request.
func (h *Hub) warmMCPStreamSlot(ctx context.Context, entry *liveMCPIngress) {
	for ctx.Err() == nil {
		select {
		case h.mcpWarmBudget <- struct{}{}:
		case <-ctx.Done():
			return
		}
		conn, err := h.requestMCPStream(ctx, []*liveMCPIngress{entry}, "open_mcp_warm")
		if err != nil {
			<-h.mcpWarmBudget
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		timer := time.NewTimer(mcpWarmIdle)
		h.mcpWarmReady.Add(1)
		select {
		case entry.warm <- conn:
			// HTTP request now owns the connection.
		case <-timer.C:
			conn.Close()
		case <-ctx.Done():
			conn.Close()
		}
		timer.Stop()
		h.mcpWarmReady.Add(-1)
		<-h.mcpWarmBudget
	}
}

func (h *Hub) acquireMCPStream(ctx context.Context, candidates []*liveMCPIngress) (net.Conn, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	for i := len(candidates) - 1; i >= 0; i-- {
		for {
			select {
			case conn := <-candidates[i].warm:
				select {
				case <-candidates[i].done:
					conn.Close()
					goto nextCandidate
				default:
				}
				if isIdleStreamClosed(conn) {
					conn.Close()
					continue
				}
				if ctx.Err() != nil {
					conn.Close()
					return nil, false, ctx.Err()
				}
				h.mcpWarmHits.Add(1)
				return conn, true, nil
			default:
				goto nextCandidate
			}
		}
	nextCandidate:
	}
	h.mcpColdDials.Add(1)
	conn, err := h.requestMCPStream(ctx, candidates, "open_mcp")
	return conn, false, err
}

func (h *Hub) OnlineMCPIngresses() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, list := range h.mcpIngresses {
		if len(list) > 0 {
			n++
		}
	}
	return n
}

func hijackProto(w http.ResponseWriter, proto string) (net.Conn, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return nil, errors.New("hijack unsupported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: " + proto + "\r\nConnection: Upgrade\r\n\r\n")
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if rw.Reader.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: rw.Reader}, nil
	}
	return conn, nil
}

func writeRelayMCPHeaders(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, GET, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Session-Id, MCP-Protocol-Version")
	w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, WWW-Authenticate")
}

func detectExternalOrigin(r *http.Request) string {
	scheme := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	if scheme != "https" && scheme != "http" {
		if r.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	host := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0])
	if host == "" {
		host = r.Host
	}
	return scheme + "://" + host
}

func extractIngressFromResource(raw string) string {
	idx := strings.Index(raw, "/mcp/in_")
	if idx < 0 {
		return ""
	}
	rest := raw[idx+len("/mcp/"):]
	id, _, _ := strings.Cut(rest, "/")
	id, _, _ = strings.Cut(id, "?")
	if strings.HasPrefix(id, "in_") && len(id) <= 64 {
		return id
	}
	return ""
}

func (h *Hub) resolveSingleOrResourceIngress(r *http.Request) (ingressID, prefix string) {
	if id := extractIngressFromResource(r.URL.Query().Get("resource")); id != "" {
		return id, "/mcp/" + id
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.mcpIngresses) == 1 {
		for k, list := range h.mcpIngresses {
			if len(list) > 0 {
				return k, ""
			}
		}
	}
	return "", ""
}

func (h *Hub) forwardToIngress(w http.ResponseWriter, r *http.Request, ingressID, targetPath, ingressPrefix string) {
	isBrowserPage := strings.HasPrefix(targetPath, "/m/") || targetPath == "/m" || targetPath == "/j" || strings.HasPrefix(targetPath, "/j/")
	if !isBrowserPage {
		writeRelayMCPHeaders(w)
	}
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !strings.HasPrefix(ingressID, "in_") || len(ingressID) > 64 {
		http.Error(w, "invalid mcp ingress id", http.StatusNotFound)
		return
	}

	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, mcpMaxReqBytes+1))
		if err != nil {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		if int64(len(body)) > mcpMaxReqBytes {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
	}

	h.mu.Lock()
	h.ensureMCP()
	candidates := append([]*liveMCPIngress(nil), h.mcpIngresses[ingressID]...)
	h.mu.Unlock()
	if len(candidates) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "目标 Magterm 主控入口当前未在线"})
		return
	}

	streamStarted := time.Now()
	streamConn, warm, err := h.acquireMCPStream(r.Context(), candidates)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if errors.Is(err, errMCPStreamTimeout) {
			w.WriteHeader(http.StatusGatewayTimeout)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "等待 Magterm 主控回连超时"})
		} else {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "无法唤醒目标 Magterm 主控入口"})
		}
		return
	}
	streamWait := time.Since(streamStarted)
	rpcStarted := time.Now()
	defer streamConn.Close()

	h.activeSessions.Add(1)
	defer h.activeSessions.Add(-1)

	reqDone := make(chan struct{})
	defer close(reqDone)
	go func() {
		select {
		case <-r.Context().Done():
			_ = streamConn.Close()
		case <-reqDone:
		}
	}()

	hdrs := map[string]string{}
	for _, k := range []string{"Authorization", "Cookie", "Content-Type", "Accept", "User-Agent", "Accept-Encoding", "If-None-Match", "Mcp-Session-Id", "MCP-Protocol-Version"} {
		if v := strings.TrimSpace(r.Header.Get(k)); v != "" {
			hdrs[k] = v
		}
	}
	if xff := clientRemoteIP(r); xff != "" {
		hdrs["X-Forwarded-For"] = xff
	}
	var legacyTok string
	if after, ok := strings.CutPrefix(targetPath, "/mcp/mt_"); ok && !strings.Contains(after, "/") {
		legacyTok = "mt_" + after
	}
	fwd := mcpForwardReq{
		Method:        r.Method,
		TargetPath:    targetPath,
		Token:         legacyTok,
		RawQuery:      r.URL.RawQuery,
		PublicOrigin:  detectExternalOrigin(r),
		IngressPrefix: ingressPrefix,
		Headers:       hdrs,
		Body:          body,
	}
	_ = streamConn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := json.NewEncoder(streamConn).Encode(fwd); err != nil {
		http.Error(w, "upstream write failed", http.StatusBadGateway)
		return
	}
	_ = streamConn.SetWriteDeadline(time.Time{})
	_ = streamConn.SetReadDeadline(time.Now().Add(55 * time.Second))

	var reply mcpForwardResp
	if err := json.NewDecoder(io.LimitReader(streamConn, mcpMaxRespBytes+65536)).Decode(&reply); err != nil {
		http.Error(w, "upstream read failed", http.StatusBadGateway)
		return
	}
	for k, v := range reply.Headers {
		w.Header().Set(k, v)
	}
	if !isBrowserPage {
		writeRelayMCPHeaders(w)
	}
	mode := "cold"
	if warm {
		mode = "warm"
	}
	w.Header().Set("Server-Timing", fmt.Sprintf("magterm_stream;dur=%.1f;desc=%s, magterm_rpc;dur=%.1f", float64(streamWait)/float64(time.Millisecond), mode, float64(time.Since(rpcStarted))/float64(time.Millisecond)))
	status := reply.Status
	if status < 100 || status > 599 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if len(reply.Body) > 0 {
		_, _ = w.Write(reply.Body)
	}
}

func (h *Hub) mountMCPIngressRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v2/mcp-ingress", func(w http.ResponseWriter, r *http.Request) {
		ctrlPub, err := verifyCtrlReq(r, "mcp-ingress")
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		ingressID := MCPIngressID(ctrlPub)
		conn, err := hijackProto(w, "magterm-mcp-ingress")
		if err != nil {
			return
		}
		defer conn.Close()

		entry := &liveMCPIngress{
			ingressID: ingressID,
			ctrlPub:   ctrlPub,
			conn:      conn,
			enc:       json.NewEncoder(conn),
		}
		if r.Header.Get("X-Magterm-MCP-Warm") == "1" {
			entry.warm = make(chan net.Conn)
		}
		if err := entry.send(mcpControlMsg{Type: "ack", IngressID: ingressID, Ts: time.Now().UnixMilli()}); err != nil {
			return
		}

		entryCtx, entryCancel := context.WithCancel(r.Context())
		defer entryCancel()
		entry.done = entryCtx.Done()
		h.mu.Lock()
		h.ensureMCP()
		prev := append([]*liveMCPIngress(nil), h.mcpIngresses[ingressID]...)
		h.mcpIngresses[ingressID] = []*liveMCPIngress{entry}
		h.mu.Unlock()
		for _, old := range prev {
			_ = old.conn.Close()
		}

		defer func() {
			h.mu.Lock()
			cur := h.mcpIngresses[ingressID]
			out := cur[:0]
			for _, item := range cur {
				if item != entry {
					out = append(out, item)
				}
			}
			if len(out) == 0 {
				delete(h.mcpIngresses, ingressID)
			} else {
				h.mcpIngresses[ingressID] = out
			}
			h.mu.Unlock()
		}()

		if entry.warm != nil && cap(h.mcpWarmBudget) > 0 {
			for i := 0; i < mcpWarmSlots; i++ {
				go h.warmMCPStreamSlot(entryCtx, entry)
			}
		}
		sc := bufio.NewScanner(conn)
		sc.Buffer(make([]byte, 4096), 64*1024)
		for {
			_ = conn.SetReadDeadline(time.Now().Add(35 * time.Second))
			if !sc.Scan() {
				return
			}
			var msg mcpControlMsg
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				return
			}
			switch msg.Type {
			case "ping":
				_ = entry.send(mcpControlMsg{Type: "pong", Ts: msg.Ts})
			case "join_slot":
				ttl := msg.TTLS
				if ttl <= 0 {
					ttl = 300
				} else if ttl > 900 {
					ttl = 900
				}
				h.registerJoinSlot(msg.SlotHash, ingressID, time.Duration(ttl)*time.Second)
			case "bye":
				return
			}
		}
	})

	mux.HandleFunc("/v2/mcp-stream", func(w http.ResponseWriter, r *http.Request) {
		sid := headerAny(r, "Stream")
		if sid == "" {
			http.Error(w, "missing stream id", http.StatusBadRequest)
			return
		}
		h.mu.Lock()
		h.ensureMCP()
		ch, ok := h.mcpStreams[sid]
		if ok {
			delete(h.mcpStreams, sid)
		}
		h.mu.Unlock()
		if !ok {
			http.Error(w, "unknown or expired mcp stream", http.StatusNotFound)
			return
		}
		conn, err := hijackProto(w, "magterm-mcp-stream")
		if err != nil {
			return
		}
		select {
		case ch.conn <- conn:
		case <-ch.done:
			_ = conn.Close()
		}
	})

	mux.HandleFunc("/mcp/{ingress}", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.PathValue("ingress"))
		h.forwardToIngress(w, r, id, "/mcp", "/mcp/"+id)
	})
	mux.HandleFunc("/mcp/{ingress}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.PathValue("ingress"))
		rest := strings.TrimLeft(r.PathValue("rest"), "/")
		h.forwardToIngress(w, r, id, "/mcp/"+rest, "/mcp/"+id)
	})

	mux.HandleFunc("/m/{ingress}", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.PathValue("ingress"))
		dst := "/m/" + id + "/"
		if r.URL.RawQuery != "" {
			dst += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, dst, http.StatusFound)
	})
	mux.HandleFunc("/m/{ingress}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.PathValue("ingress"))
		rest := strings.TrimLeft(r.PathValue("rest"), "/")
		h.forwardToIngress(w, r, id, "/m/"+rest, "/m/"+id)
	})

	for _, wk := range []string{"oauth-protected-resource", "oauth-authorization-server", "openid-configuration"} {
		wkName := wk
		mux.HandleFunc("/.well-known/"+wkName+"/mcp/{ingress}", func(w http.ResponseWriter, r *http.Request) {
			id := strings.TrimSpace(r.PathValue("ingress"))
			h.forwardToIngress(w, r, id, "/.well-known/"+wkName, "/mcp/"+id)
		})
		mux.HandleFunc("/.well-known/"+wkName+"/mcp/{ingress}/{extra...}", func(w http.ResponseWriter, r *http.Request) {
			id := strings.TrimSpace(r.PathValue("ingress"))
			h.forwardToIngress(w, r, id, "/.well-known/"+wkName, "/mcp/"+id)
		})
		mux.HandleFunc("/.well-known/"+wkName, func(w http.ResponseWriter, r *http.Request) {
			id, pfx := h.resolveSingleOrResourceIngress(r)
			if id == "" {
				http.NotFound(w, r)
				return
			}
			h.forwardToIngress(w, r, id, "/.well-known/"+wkName, pfx)
		})
	}

	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		id, pfx := h.resolveSingleOrResourceIngress(r)
		if id == "" {
			http.NotFound(w, r)
			return
		}
		h.forwardToIngress(w, r, id, "/mcp", pfx)
	})
	for _, act := range []string{"register", "authorize", "token", "jwks"} {
		actName := act
		mux.HandleFunc("/oauth/"+actName, func(w http.ResponseWriter, r *http.Request) {
			id, pfx := h.resolveSingleOrResourceIngress(r)
			if id == "" {
				http.NotFound(w, r)
				return
			}
			h.forwardToIngress(w, r, id, "/oauth/"+actName, pfx)
		})
	}
}

func RunMCPIngressClient(ctx context.Context, relayAddr string, ctrlKey FabricKey, handler http.Handler, onState func(online bool, ingressID string, err error)) error {
	return RunMCPIngressClientWithSlots(ctx, relayAddr, ctrlKey, handler, nil, nil, onState)
}

func RunMCPIngressClientWithSlots(ctx context.Context, relayAddr string, ctrlKey FabricKey, handler http.Handler, slotSource func() []JoinSlotAnnouncement, slotSignal <-chan struct{}, onState func(online bool, ingressID string, err error)) error {
	backoff := time.Second
	expectedID := MCPIngressID(ctrlKey.PubHex)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		dCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		hdrs := DualControllerHeaders(ctrlKey, "mcp-ingress", "", "")
		hdrs["X-Magterm-MCP-Warm"] = "1"
		conn, err := dialUpgradeWithHeaders(dCtx, relayAddr, "/v2/mcp-ingress", "magterm-mcp-ingress", hdrs)
		cancel()
		if err != nil {
			if onState != nil {
				onState(false, expectedID, err)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			if backoff < 8*time.Second {
				backoff *= 2
			}
			continue
		}

		sc := bufio.NewScanner(conn)
		sc.Buffer(make([]byte, 4096), 64*1024)
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if !sc.Scan() {
			_ = conn.Close()
			if onState != nil {
				onState(false, expectedID, errors.New("mcp-ingress handshake closed"))
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			continue
		}
		_ = conn.SetReadDeadline(time.Time{})
		var ack mcpControlMsg
		if err := json.Unmarshal(sc.Bytes(), &ack); err != nil || ack.Type != "ack" {
			_ = conn.Close()
			if onState != nil {
				onState(false, expectedID, errors.New("mcp-ingress invalid ack"))
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			continue
		}

		backoff = 250 * time.Millisecond
		ingressID := ack.IngressID
		if ingressID == "" {
			ingressID = expectedID
		}
		if onState != nil {
			onState(true, ingressID, nil)
		}

		done := make(chan struct{})
		var writeMu sync.Mutex
		enc := json.NewEncoder(conn)
		pushSlots := func() {
			if slotSource == nil {
				return
			}
			slots := slotSource()
			if len(slots) == 0 {
				return
			}
			writeMu.Lock()
			defer writeMu.Unlock()
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			for _, s := range slots {
				if s.SlotHash == "" || s.TTLS <= 0 {
					continue
				}
				_ = enc.Encode(mcpControlMsg{Type: "join_slot", SlotHash: s.SlotHash, TTLS: s.TTLS, Ts: time.Now().UnixMilli()})
			}
			_ = conn.SetWriteDeadline(time.Time{})
		}
		pushSlots()
		if slotSignal != nil {
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case <-done:
						return
					case <-slotSignal:
						pushSlots()
					}
				}
			}()
		}
		wdCfg := defaultControlWatchdogConfig()
		watchdog := startControlWatchdog(ctx, done, conn, wdCfg, nil, func() error {
			writeMu.Lock()
			defer writeMu.Unlock()
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			err := enc.Encode(mcpControlMsg{Type: "ping", Ts: time.Now().UnixMilli()})
			_ = conn.SetWriteDeadline(time.Time{})
			return err
		}, func() {
			writeMu.Lock()
			_ = conn.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
			_ = enc.Encode(mcpControlMsg{Type: "bye", Ts: time.Now().UnixMilli()})
			writeMu.Unlock()
		})

		for {
			_ = conn.SetReadDeadline(time.Now().Add(wdCfg.readDeadline()))
			if !sc.Scan() {
				break
			}
			watchdog.TouchInbound()
			var msg mcpControlMsg
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				break
			}
			if msg.StreamID != "" {
				switch msg.Type {
				case "open_mcp":
					go serveMCPStream(ctx, relayAddr, msg.StreamID, handler, 15*time.Second)
				case "open_mcp_warm":
					go serveMCPStream(ctx, relayAddr, msg.StreamID, handler, mcpWarmRead)
				}
			}
		}
		close(done)
		_ = conn.Close()
		if onState != nil && ctx.Err() == nil {
			onState(false, ingressID, errors.New("连接已断开，正在自动重连"))
		}
	}
}

func serveMCPStream(ctx context.Context, relayAddr, streamID string, handler http.Handler, idleTimeout time.Duration) {
	sCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	streamConn, err := dialUpgradeWithHeaders(sCtx, relayAddr, "/v2/mcp-stream", "magterm-mcp-stream", map[string]string{
		"X-Magterm-Stream":  streamID,
		"X-Magpiper-Stream": streamID,
	})
	cancel()
	if err != nil {
		return
	}
	defer streamConn.Close()
	stopStream := context.AfterFunc(ctx, func() { streamConn.Close() })
	defer stopStream()

	_ = streamConn.SetReadDeadline(time.Now().Add(idleTimeout))
	var fwd mcpForwardReq
	if err := json.NewDecoder(io.LimitReader(streamConn, mcpMaxReqBytes+65536)).Decode(&fwd); err != nil {
		return
	}
	_ = streamConn.SetReadDeadline(time.Time{})

	targetPath := fwd.TargetPath
	if targetPath == "" {
		targetPath = "/mcp"
		if fwd.Token != "" {
			targetPath = "/mcp/" + fwd.Token
		}
	}
	targetURL := "http://127.0.0.1:18781" + targetPath
	if fwd.RawQuery != "" {
		targetURL += "?" + fwd.RawQuery
	}

	reqCtx, reqCancel := context.WithCancel(ctx)
	defer reqCancel()
	// The one-shot protocol has no further bytes from the relay after
	// fwd. A peer close cancels long polls/handlers promptly.
	go func() { var b [1]byte; _, _ = streamConn.Read(b[:]); reqCancel() }()

	httpReq, err := http.NewRequestWithContext(reqCtx, fwd.Method, targetURL, bytes.NewReader(fwd.Body))
	if err != nil {
		return
	}
	for k, v := range fwd.Headers {
		httpReq.Header.Set(k, v)
	}
	if fwd.PublicOrigin != "" {
		httpReq.Header.Set("X-Magterm-Public-Origin", fwd.PublicOrigin)
	}
	if fwd.IngressPrefix != "" {
		httpReq.Header.Set("X-Magterm-Ingress-Prefix", fwd.IngressPrefix)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httpReq)
	res := rec.Result()
	defer res.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(res.Body, mcpMaxRespBytes))

	outHdrs := map[string]string{}
	for _, k := range []string{
		"Content-Type",
		"Mcp-Session-Id",
		"Allow",
		"Location",
		"WWW-Authenticate",
		"Set-Cookie",
		"Cache-Control",
		"ETag",
		"Vary",
		"Content-Encoding",
		"X-Magterm-Shell-Revision",
		"Service-Worker-Allowed",
		"Content-Security-Policy",
		"Pragma",
		"X-Frame-Options",
		"X-Content-Type-Options",
		"Retry-After",
		"X-Magterm-Join-Slot",
	} {
		if v := res.Header.Get(k); v != "" {
			outHdrs[k] = v
		}
	}
	_ = streamConn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	_ = json.NewEncoder(streamConn).Encode(mcpForwardResp{
		Status:  res.StatusCode,
		Headers: outHdrs,
		Body:    respBody,
	})
}

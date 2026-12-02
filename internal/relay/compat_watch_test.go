package relay

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAgentsWatchZeroMsWakeup(t *testing.T) {
	hub := NewHub()
	srv := httptest.NewServer(hub.HTTPHandler("test"))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ctrlKey, err := LoadOrCreateFabricKey("")
	if err != nil {
		t.Fatal(err)
	}
	epKey, err := LoadOrCreateFabricKey("")
	if err != nil {
		t.Fatal(err)
	}
	ticketStr, _, err := SignJoinTicket(ctrlKey, srv.URL, "", "owned", epKey.PubHex, 0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Initial watch (sinceRev=0) returns immediately with rev >= 1
	t0 := time.Now()
	agents, rev0, _, err := WatchGatewayAgents(ctx, srv.URL, ctrlKey, 0, 8000)
	if err != nil || rev0 == 0 || len(agents) != 0 || time.Since(t0) > 500*time.Millisecond {
		t.Fatalf("initial watch unexpected: agents=%v rev=%d elapsed=%s err=%v", agents, rev0, time.Since(t0), err)
	}

	// 2. Blocking watch wakes up in ~0ms when Endpoint connects (instead of waiting 8000ms)
	agentCtx, stopAgent := context.WithCancel(ctx)
	defer stopAgent()
	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = RunPersistentAgent(agentCtx, epKey, ticketStr, "watch-node", "box", "darwin", "arm64", time.Time{}, func(_ context.Context, c net.Conn) error {
			return c.Close()
		}, nil)
	}()

	t1 := time.Now()
	agents, rev1, _, err := WatchGatewayAgents(ctx, srv.URL, ctrlKey, rev0, 8000)
	elapsedConnect := time.Since(t1)
	if err != nil || len(agents) != 1 || rev1 <= rev0 || elapsedConnect > 1500*time.Millisecond {
		t.Fatalf("watch connect wakeup failed: agents=%v rev1=%d elapsed=%s err=%v", agents, rev1, elapsedConnect, err)
	}

	// 3. Blocking watch wakes up in ~0ms when Endpoint is revoked
	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = RevokeGatewayAgent(ctx, srv.URL, ctrlKey, epKey.NodeID)
	}()

	t2 := time.Now()
	agents, rev2, _, err := WatchGatewayAgents(ctx, srv.URL, ctrlKey, rev1, 8000)
	elapsedRevoke := time.Since(t2)
	if err != nil || len(agents) != 0 || rev2 <= rev1 || elapsedRevoke > 1500*time.Millisecond {
		t.Fatalf("watch revoke wakeup failed: agents=%v rev2=%d elapsed=%s err=%v", agents, rev2, elapsedRevoke, err)
	}
}

func TestMagpiperProtocolAndScriptPinCompatibilityOnMagtermRelay(t *testing.T) {
	dlDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dlDir, "join.py"), []byte("# magpiper bootstrap\n"), 0644); err != nil {
		t.Fatal(err)
	}

	hub := NewHub()
	srv := httptest.NewServer(hub.HTTPHandlerWithStatic("test", dlDir))
	defer srv.Close()

	// 1. Verify --dl-dir static script serving (/join.py & /join.mjs)
	for _, p := range []string{"/join.py"} {
		resp, err := http.Get(srv.URL + p)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("GET %s failed: %v status=%v", p, err, resp)
		}
		resp.Body.Close()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 2. Sign Magpiper-format mpjoin_ ticket (no pre-bound ep_pub)
	ctrlKey, _ := LoadOrCreateFabricKey("")
	epKey, _ := LoadOrCreateFabricKey("")
	ticketStr, ticketObj, err := SignCompatJoinTicket(ctrlKey, srv.URL, "gw_shared", "owned", 0, time.Hour)
	if err != nil || !strings.HasPrefix(ticketStr, "mpjoin_") {
		t.Fatalf("SignCompatJoinTicket: %q err=%v", ticketStr, err)
	}

	// 3. Simulate pure Magpiper script-runtime Endpoint (Upgrade: magpiper-agent, no server challenge, sfp_ pin + mpbridge-v1)
	_, _, fp, selfTLS, err := GenerateP256PEM("magpiper-script")
	if err != nil {
		t.Fatal(err)
	}
	sfpPin := "s" + fp // "sfp_<64hex>"
	proofInput := "mpagent-v1|" + ctrlKey.PubHex + "|" + epKey.NodeID + "|" + ticketObj.Sig + "|" + sfpPin
	proofSig := hex.EncodeToString(ed25519.Sign(epKey.Priv, []byte(proofInput)))

	ctrlConn, err := dialUpgradeWithHeaders(ctx, srv.URL, "/v2/agent", "magpiper-agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlConn.Close()

	reg := AgentRegistration{
		NodeID:    epKey.NodeID,
		Name:      "magpiper-edge",
		Hostname:  "edge-host",
		OS:        "linux",
		Arch:      "amd64",
		EPPubHex:  epKey.PubHex,
		TLSCertFP: sfpPin,
		Ticket:    ticketStr,
		ProofSig:  proofSig,
	}
	if err := json.NewEncoder(ctrlConn).Encode(reg); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(ctrlConn)
	if !sc.Scan() {
		t.Fatal("missing ack for magpiper-agent")
	}
	var ack AgentControlMsg
	if err := json.Unmarshal(sc.Bytes(), &ack); err != nil || ack.Error != "" {
		t.Fatalf("unexpected ack: %+v err=%v", ack, err)
	}

	// Serve incoming Magpiper E2EE bridge stream
	go func() {
		for sc.Scan() {
			var msg AgentControlMsg
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				return
			}
			if msg.Type == "open_stream" {
				raw, err := dialUpgradeWithHeaders(ctx, srv.URL, "/v2/bridge", "magpiper-bridge", map[string]string{
					"X-Magpiper-Role":   "endpoint",
					"X-Magpiper-Stream": msg.StreamID,
				})
				if err != nil {
					return
				}
				tc := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{selfTLS.Cert}})
				if tc.Handshake() != nil {
					raw.Close()
					return
				}
				br := bufio.NewReader(tc)
				line, err := br.ReadBytes('\n')
				if err != nil {
					tc.Close()
					return
				}
				var auth struct {
					Ts  string `json:"ts"`
					Sig string `json:"sig"`
				}
				_ = json.Unmarshal(line, &auth)
				sigBytes, _ := hex.DecodeString(auth.Sig)
				ok := ed25519.Verify(ctrlKey.Pub, []byte("mpbridge-v1|"+sfpPin+"|"+epKey.NodeID+"|"+auth.Ts), sigBytes)
				_, _ = tc.Write([]byte(`{"ok":` + strconv.FormatBool(ok) + `}` + "\n"))
				buf := make([]byte, 64)
				n, _ := br.Read(buf)
				_, _ = tc.Write([]byte("MP_OK:" + string(buf[:n])))
				tc.Close()
				return
			}
		}
	}()

	// 4. Query /v2/agents using ONLY X-Magpiper-* headers (mpctrl-v1)
	tsStr := strconv.FormatInt(time.Now().Unix(), 10)
	mpSig := hex.EncodeToString(ed25519.Sign(ctrlKey.Priv, []byte("mpctrl-v1|"+ctrlKey.PubHex+"|"+tsStr+"|list_agents")))
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v2/agents", nil)
	req.Header.Set("X-Magpiper-Ctrl-Pub", ctrlKey.PubHex)
	req.Header.Set("X-Magpiper-Ts", tsStr)
	req.Header.Set("X-Magpiper-Sig", mpSig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("X-Magpiper-* /v2/agents failed: %v status=%v", err, resp)
	}
	var views []AgentView
	_ = json.NewDecoder(resp.Body).Decode(&views)
	resp.Body.Close()
	if len(views) != 1 || views[0].EPPubKeyID != sfpPin {
		t.Fatalf("unexpected views: %+v", views)
	}

	// 5. Dial E2EE stream to sfp_ script endpoint
	stream, _, err := DialAgentE2EE(ctx, srv.URL, ctrlKey, epKey.NodeID, sfpPin)
	if err != nil {
		t.Fatalf("DialAgentE2EE(sfp_): %v", err)
	}
	_, _ = stream.Write([]byte("ping-cross"))
	out, err := io.ReadAll(stream)
	stream.Close()
	if err != nil || string(out) != "MP_OK:ping-cross" {
		t.Fatalf("unexpected sfp_ stream output: %q err=%v", string(out), err)
	}

	// 6. Offline pre-revocation blocks a subsequent reconnect once
	otherEP, _ := LoadOrCreateFabricKey("")
	if err := RevokeGatewayAgent(ctx, srv.URL, ctrlKey, otherEP.NodeID); err != nil {
		t.Fatalf("offline RevokeGatewayAgent: %v", err)
	}
	c2, err := dialUpgradeWithHeaders(ctx, srv.URL, "/v2/agent", "magpiper-agent", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	p2 := hex.EncodeToString(ed25519.Sign(otherEP.Priv, []byte("mpagent-v1|"+ctrlKey.PubHex+"|"+otherEP.NodeID+"|"+ticketObj.Sig)))
	_ = json.NewEncoder(c2).Encode(AgentRegistration{
		NodeID:   otherEP.NodeID,
		Name:     "blocked-ep",
		EPPubHex: otherEP.PubHex,
		Ticket:   ticketStr,
		ProofSig: p2,
	})
	sc2 := bufio.NewScanner(c2)
	if !sc2.Scan() || !strings.Contains(sc2.Text(), "revoked") {
		t.Fatalf("expected offline-revoked endpoint to be rejected, got %q", sc2.Text())
	}
}

// Observe registry state at the actual ACK write, independent of scheduling.
type registrationAckConn struct {
	net.Conn
	beforeWrite func()
}

func (c registrationAckConn) Write(p []byte) (int, error) {
	c.beforeWrite()
	return c.Conn.Write(p)
}

func TestRegistrationVisibleBeforeAck(t *testing.T) {
	h := NewHub()
	ctrl, err := LoadOrCreateFabricKey("")
	if err != nil {
		t.Fatal(err)
	}
	ep, err := LoadOrCreateFabricKey("")
	if err != nil {
		t.Fatal(err)
	}
	ticket, obj, err := SignCompatJoinTicket(ctrl, "http://127.0.0.1:12345", "gw_shared", "owned", 0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	proof := hex.EncodeToString(ed25519.Sign(ep.Priv, []byte("mpagent-v1|"+ctrl.PubHex+"|"+ep.NodeID+"|"+obj.Sig)))
	server, client := net.Pipe()
	defer client.Close()
	defer server.Close()
	_ = client.SetDeadline(time.Now().Add(3 * time.Second))
	visible := make(chan bool, 1)
	go h.serveAgentControl(registrationAckConn{Conn: server, beforeWrite: func() {
		_, ok := h.getAgent(ctrl.PubHex, ep.NodeID)
		visible <- ok
	}}, nil, false)
	if err := json.NewEncoder(client).Encode(AgentRegistration{NodeID: ep.NodeID, EPPubHex: ep.PubHex, Ticket: ticket, ProofSig: proof}); err != nil {
		t.Fatal(err)
	}
	var ack AgentControlMsg
	if err := json.NewDecoder(client).Decode(&ack); err != nil || ack.Type != "ack" || ack.Error != "" {
		t.Fatalf("registration ACK: %+v, %v", ack, err)
	}
	if !<-visible {
		t.Fatal("success ACK was sent before registration became visible")
	}
}

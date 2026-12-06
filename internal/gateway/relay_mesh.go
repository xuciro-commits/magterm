package gateway

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
	"magterm/internal/version"
)

const JoinBundlePrefix = "mtjoin1_"

type JoinBundle struct {
	Name       string `json:"n"`
	NodeID     string `json:"id"`
	Role       string `json:"r,omitempty"`
	Ticket     string `json:"t"`
	EPPub      string `json:"ep,omitempty"`
	ProofSig   string `json:"ps,omitempty"`
	Token      string `json:"k,omitempty"`
	CtrlPEM    string `json:"cp"`
	CtrlFP     string `json:"cf"`
	CertPEM    string `json:"ec"`
	KeyPEM     string `json:"ek"`
	NearbyPass bool   `json:"nearby_pass,omitempty"`
}

func (b JoinBundle) IsGatewayRole() bool {
	return strings.TrimSpace(b.Role) == "gateway"
}

func EncodeJoinBundle(b JoinBundle) string {
	raw, _ := json.Marshal(b)
	return JoinBundlePrefix + base64.RawURLEncoding.EncodeToString(raw)
}

func DecodeJoinBundle(raw string) (JoinBundle, relay.Identity, relay.JoinTicket, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, JoinBundlePrefix) {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("无效接入凭证（须以 mtjoin1_ 开头）")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, JoinBundlePrefix))
	if err != nil {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("接入凭证编码损坏")
	}
	var jb JoinBundle
	if err := json.Unmarshal(b, &jb); err != nil {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("接入凭证格式无效")
	}
	ticket, err := relay.ParseAndVerifyJoinTicket(jb.Ticket, false)
	if err != nil {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("接入票据校验失败")
	}
	if ticket.Gateway == "" && !jb.NearbyPass {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("无中继接入必须经过本地配对")
	}
	if jb.EPPub != "" {
		epBytes, e1 := hex.DecodeString(jb.EPPub)
		sigBytes, e2 := hex.DecodeString(jb.ProofSig)
		wantID, e3 := relay.NodeIDFromPublicKey(epBytes)
		msg := []byte("mpagent-v1|" + ticket.CtrlPub + "|" + jb.NodeID + "|" + ticket.Sig)
		if e1 != nil || e2 != nil || e3 != nil || jb.NodeID != wantID || len(sigBytes) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(epBytes), msg, sigBytes) {
			return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("端点身份签名校验失败")
		}
	} else {
		tokBytes, err := hex.DecodeString(jb.Token)
		if err != nil || len(tokBytes) != 32 {
			return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("端点令牌无效")
		}
		sum := sha256.Sum256(tokBytes)
		wantPub := "sh_" + hex.EncodeToString(sum[:])
		if ticket.EndpointPub != wantPub || jb.NodeID != "nd_"+wantPub[3:19] {
			return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("接入签名校验失败")
		}
	}
	epTLS, err := relay.IdentityFromPEM([]byte(jb.CertPEM), []byte(jb.KeyPEM))
	if err != nil || !strings.HasPrefix(jb.CtrlFP, "fp_") {
		return JoinBundle{}, relay.Identity{}, relay.JoinTicket{}, errors.New("端点证书无效")
	}
	return jb, epTLS, ticket, nil
}

func joinedStatePath(dir string) string { return filepath.Join(dir, "joined_relay.json") }

func SaveJoinedBundle(dir, rawBundle string) (JoinBundle, error) {
	jb, _, _, err := DecodeJoinBundle(rawBundle)
	if err != nil {
		return JoinBundle{}, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return JoinBundle{}, err
	}
	data, _ := json.Marshal(jb)
	return jb, os.WriteFile(joinedStatePath(dir), append(data, '\n'), 0600)
}

func RemoveJoinedBundle(dir string) error {
	err := os.Remove(joinedStatePath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func LeaveJoinedBundle(dir string) error {
	raw, e := os.ReadFile(joinedStatePath(dir))
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	var jb JoinBundle
	if json.Unmarshal(raw, &jb) == nil && jb.NearbyPass {
		store, e := engine.OpenWorker(dir)
		if e != nil {
			return e
		}
		e = store.RevokeNearbyPass(jb.Ticket)
		store.Close()
		if e != nil {
			return e
		}
	}
	return RemoveJoinedBundle(dir)
}

type singleConnListener struct {
	conn      net.Conn
	once      sync.Once
	closeOnce sync.Once
	done      chan struct{}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() { c = l.conn })
	if c != nil {
		return &notifyCloseConn{Conn: c, closeListener: l.Close}, nil
	}
	<-l.done
	return nil, net.ErrClosed
}
func (l *singleConnListener) Close() error {
	l.closeOnce.Do(func() { _ = l.conn.Close(); close(l.done) })
	return nil
}
func (l *singleConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

type notifyCloseConn struct {
	net.Conn
	closeListener func() error
}

func (c *notifyCloseConn) Close() error { return c.closeListener() }

func ensureRemoteWorkspace(store *engine.Store) {
	home, _ := os.UserHomeDir()
	if home == "" || home == "/" {
		home = os.TempDir()
	}
	_, _ = store.AddWorkspace(engine.Admin, engine.Workspace{Name: "remote", Root: home})
}

func ServeRelayBundle(ctx context.Context, store *engine.Store, jb JoinBundle, onRevoke func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, epTLS, _, err := DecodeJoinBundle(EncodeJoinBundle(jb))
	if err != nil {
		return err
	}
	if jb.NearbyPass && !store.CheckNearbyPass(jb.Ticket, time.Now()) {
		return errors.New("局域网配对通行证已过期或撤销")
	}
	ensureRemoteWorkspace(store)
	host, _ := os.Hostname()
	baseHandler := Server{Store: store, AdminToken: "e2ee", AllowRemote: true}.Handler()
	var handler http.Handler = baseHandler
	if !jb.IsGatewayRole() {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			if p == "/" || p == "/mcp" || strings.HasPrefix(p, "/api/v1/topology") || strings.HasPrefix(p, "/api/v1/relay") || strings.HasPrefix(p, "/api/v1/clients") || strings.HasPrefix(p, "/api/v1/routed-tools/") || strings.HasPrefix(p, "/api/v1/delegated-routed-tools/") {
				write(w, http.StatusForbidden, map[string]string{"error": "纯执行终端不开放主控与网关管理接口"})
				return
			}
			baseHandler.ServeHTTP(w, r)
		})
	}
	if jb.NearbyPass {
		original := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !store.TouchNearbyPass(jb.Ticket, time.Now()) {
				http.Error(w, "pairing expired or revoked", 403)
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/nearby/revoke" && r.Header.Get("Authorization") == "Bearer e2ee" {
				if e := store.RevokeNearbyPass(jb.Ticket); e != nil {
					fail(w, e)
					return
				}
				if onRevoke != nil {
					onRevoke()
				}
				write(w, 200, map[string]bool{"revoked": true})
				return
			}
			original.ServeHTTP(w, r)
		})
	}
	proofOrTok := jb.ProofSig
	if proofOrTok == "" {
		proofOrTok = jb.Token
	}
	return relay.RunUniversalAgent(ctx, jb.NodeID, jb.EPPub, proofOrTok, epTLS, jb.CtrlFP, jb.Ticket, jb.Name, host, runtime.GOOS, runtime.GOARCH, func(sctx context.Context, conn net.Conn) error {
		ln := &singleConnListener{conn: conn, done: make(chan struct{})}
		srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
		go func() {
			select {
			case <-sctx.Done():
				_ = ln.Close()
			case <-ln.done:
			}
		}()
		_ = srv.Serve(ln)
		return nil
	}, onRevoke, relay.NearbyOptions{Enabled: store.NearbyEnabled, Independent: jb.NearbyPass})
}

func RunJoinedRelayAgent(ctx context.Context, store *engine.Store) {
	RunJoinedRelayAgentWithMode(ctx, store, false)
}

func RunJoinedRelayAgentWithMode(ctx context.Context, store *engine.Store, agentOnly bool) {
	for {
		if ctx.Err() != nil {
			return
		}
		raw, err := os.ReadFile(joinedStatePath(store.Dir))
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
				continue
			}
		}
		var jb JoinBundle
		if json.Unmarshal(raw, &jb) != nil {
			time.Sleep(3 * time.Second)
			continue
		}
		sessionCtx, stop := context.WithCancel(ctx)
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-sessionCtx.Done():
					return
				case <-ticker.C:
					current, e := os.ReadFile(joinedStatePath(store.Dir))
					if e != nil || !bytes.Equal(current, raw) {
						if jb.NearbyPass {
							_ = store.RevokeNearbyPass(jb.Ticket)
						}
						stop()
						return
					}
					if jb.NearbyPass && !store.CheckNearbyPass(jb.Ticket, time.Now()) {
						stop()
						return
					}
				}
			}
		}()
		var wasRevoked atomic.Bool
		_ = ServeRelayBundle(sessionCtx, store, jb, func() {
			wasRevoked.Store(true)
			if jb.NearbyPass {
				_ = store.RevokeNearbyPass(jb.Ticket)
				if current, e := os.ReadFile(joinedStatePath(store.Dir)); e == nil && bytes.Equal(current, raw) {
					_ = RemoveJoinedBundle(store.Dir)
				}
				return
			}
			if current, e := os.ReadFile(joinedStatePath(store.Dir)); e == nil && bytes.Equal(current, raw) {
				_ = TriggerEndpointSelfUninstall(store, agentOnly || !jb.IsGatewayRole())
			}
		})
		stop()
		<-watchDone
		if wasRevoked.Load() && agentOnly {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func buildInstallAndJoinCmd(encodedBundle string) string {
	return buildInstallAndJoinCmdWithRole(encodedBundle, "", "terminal")
}

func buildInstallAndJoinCmdWithRole(encodedBundle, relayURL, role string) string {
	relayBase, hasPin := trimRelayURLPin(relayURL)
	isGw := strings.TrimSpace(role) == "gateway"
	binName := "magterm-agent"
	pkgPrefix := "magterm-agent"
	checkExisting := `if command -v magterm-agent >/dev/null 2>&1 && [ "$(magterm-agent version)" = "$V" ]; then magterm-agent join --autostart "$B"; else `
	if isGw {
		binName = "magterm"
		pkgPrefix = "magterm"
		checkExisting = `if command -v magterm >/dev/null 2>&1 && [ "$(magterm version)" = "$V" ]; then magterm join --autostart "$B"; else `
	}
	release := version.AgentRelease
	component := version.AgentVersion
	if isGw {
		release, component = version.Version, version.Version
	}
	ghURL := "https://github.com/xuciro-commits/magterm/releases/download/v" + release + "/" + pkgPrefix + `-${OS}-${ARCH}.tar.gz`
	dlCmd := `curl -fsSL "` + ghURL + `" -o "$TMP/mt.tgz"`
	if relayBase != "" && !hasPin {
		curlTLS := "-fsSL"
		dlCmd = `if ! curl ` + curlTLS + ` --connect-timeout 5 --max-time 20 "` + relayBase + `/dl/` + pkgPrefix + `-${OS}-${ARCH}.tar.gz" -o "$TMP/mt.tgz" 2>/dev/null && ! curl ` + curlTLS + ` --connect-timeout 5 --max-time 25 "` + relayBase + `/mcp?dl=` + pkgPrefix + `-${OS}-${ARCH}.tar.gz" -o "$TMP/mt.tgz" 2>/dev/null; then curl -fsSL "` + ghURL + `" -o "$TMP/mt.tgz"; fi`
	}
	return `set -eu; V='` + component + `'; B='` + encodedBundle + `'; ` + checkExisting + `OS="$(uname -s | tr '[:upper:]' '[:lower:]')"; ARCH="$(uname -m)"; case "$ARCH" in x86_64|amd64) ARCH=amd64;; aarch64|arm64) ARCH=arm64;; esac; mkdir -p "$HOME/.local/bin"; TMP="$(mktemp -d)"; trap 'rm -rf "$TMP"' EXIT; ` + dlCmd + `; tar -xzf "$TMP/mt.tgz" -C "$TMP"; C="$(find "$TMP" -type f -name ` + binName + ` | head -n 1)"; [ -n "$C" ] && [ "$("$C" version)" = "$V" ]; cp "$C" "$HOME/.local/bin/` + binName + `"; chmod 0755 "$HOME/.local/bin/` + binName + `"; "$HOME/.local/bin/` + binName + `" join --autostart "$B"; fi`
}

func trimRelayURLPin(relayURL string) (string, bool) {
	relayBase := strings.TrimSpace(relayURL)
	hasPin := false
	if idx := strings.IndexByte(relayBase, '#'); idx >= 0 {
		relayBase = relayBase[:idx]
		hasPin = true
	}
	relayBase = strings.TrimRight(relayBase, "/")
	return relayBase, hasPin
}

func (s Server) MintRelayJoin(p engine.Principal, name, label, relayOverride, defaultCwd string) (map[string]any, error) {
	return s.MintRelayJoinWithRole(p, name, label, "terminal", relayOverride, defaultCwd)
}

func (s Server) MintRelayJoinWithRole(p engine.Principal, name, label, role, relayOverride, defaultCwd string) (map[string]any, error) {
	if !p.Admin {
		return nil, engine.ErrDenied
	}
	relayURL := strings.TrimSpace(relayOverride)
	if relayURL == "embedded" {
		if s.EmbeddedRelay == nil {
			return nil, errors.New("当前实例未启用内置回连器")
		}
		st := s.EmbeddedRelay.Status()
		if !st.Enabled {
			var err error
			st, err = s.EmbeddedRelay.Configure(true, st.Port, st.PublicHost)
			if err != nil {
				return nil, err
			}
		}
		relayURL = st.URL
	}
	if relayURL == "" {
		relayURL = s.Store.RelayAddress()
	}
	if relayURL == "" && s.EmbeddedRelay != nil && s.EmbeddedRelay.Status().Enabled {
		relayURL = s.EmbeddedRelay.Status().URL
	}
	if relayURL == "" {
		return nil, errors.New("请先配置公网中继地址，或开启本机内置回连")
	}
	normRelay, err := relay.ValidateAddress(relayURL)
	if err != nil {
		return nil, err
	}
	ctrlKey, err := s.Store.FabricKey()
	if err != nil {
		return nil, err
	}
	ctrlTLS, err := s.Store.ControllerTLS()
	if err != nil {
		return nil, err
	}
	ctrlPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ctrlTLS.Cert.Certificate[0]}))

	epKey, err := relay.LoadOrCreateFabricKey("")
	if err != nil {
		return nil, err
	}
	nodeID := epKey.NodeID

	certPEM, keyPEM, epFP, _, err := relay.GenerateP256PEM("magterm-endpoint-" + nodeID)
	if err != nil {
		return nil, err
	}
	ticket, ticketObj, err := relay.SignCompatJoinTicket(ctrlKey, normRelay, "", "owned", 0, 365*24*time.Hour)
	if err != nil {
		return nil, err
	}
	proofSig := hex.EncodeToString(ed25519.Sign(epKey.Priv, []byte("mpagent-v1|"+ctrlKey.PubHex+"|"+nodeID+"|"+ticketObj.Sig)))

	var tags []string
	if strings.TrimSpace(role) == "gateway" {
		tags = []string{"role:gateway"}
	}
	node, err := s.Store.AddNode(p, engine.NodeCreate{
		Name:        name,
		Label:       label,
		Mode:        "relay",
		URL:         normRelay,
		SSHIdentity: epFP,
		SSHConfig:   nodeID,
		DefaultCwd:  defaultCwd,
		Tags:        tags,
	})
	if err != nil {
		return nil, err
	}
	normRole := strings.TrimSpace(role)
	if normRole == "" {
		normRole = "terminal"
	}
	jb := JoinBundle{
		Name:     node.Name,
		NodeID:   nodeID,
		Role:     normRole,
		Ticket:   ticket,
		EPPub:    epKey.PubHex,
		ProofSig: proofSig,
		CtrlPEM:  ctrlPEM,
		CtrlFP:   ctrlTLS.Fingerprint,
		CertPEM:  string(certPEM),
		KeyPEM:   string(keyPEM),
	}
	bundle := EncodeJoinBundle(jb)
	nativeBin := "magterm-agent"
	if jb.IsGatewayRole() {
		nativeBin = "magterm"
	}
	nativeCmd := nativeBin + " join --autostart " + bundle
	installCmd := buildInstallAndJoinCmdWithRole(bundle, normRelay, jb.Role)
	cmds := map[string]string{
		"native_cmd":  nativeCmd,
		"install_cmd": installCmd,
	}
	for k, v := range buildPolyJoinScripts(jb, normRelay, bundle, s.Store.NearbyEnabled()) {
		cmds[k] = v
	}
	out := map[string]any{
		"name":    node.Name,
		"label":   node.Label,
		"node_id": nodeID,
		"relay":   normRelay,
		"bundle":  bundle,
		"role":    strings.TrimSpace(role),
	}
	for k, v := range cmds {
		out[k] = v
	}
	fmtCode, rawCode, expAt := MintShortJoin(s.Store.Dir, node.Name, node.Label, role, normRelay, cmds)
	if s.MCPIngress != nil {
		s.MCPIngress.Reconcile()
	}
	claimURL, irmCmd, curlCmd := s.buildShortJoinEndpoints(context.Background(), normRelay, rawCode)
	out["short_code"] = fmtCode
	out["short_code_raw"] = rawCode
	out["short_expires_at"] = expAt
	out["claim_url"] = claimURL
	out["irm_cmd"] = irmCmd
	out["curl_cmd"] = curlCmd
	return out, nil
}

func (s Server) reissueRelayJoinForExistingNode(p engine.Principal, name string) (map[string]any, error) {
	if !p.Admin {
		return nil, engine.ErrDenied
	}
	existing, err := s.Store.Node(strings.TrimSpace(name))
	if err != nil || !existing.IsRelay() {
		return nil, errors.New("当前邀请会话已失效，请关闭后重新生成邀请")
	}
	normRelay, err := relay.ValidateAddress(existing.URL)
	if err != nil {
		return nil, err
	}
	ctrlKey, err := s.Store.FabricKey()
	if err != nil {
		return nil, err
	}
	ctrlTLS, err := s.Store.ControllerTLS()
	if err != nil {
		return nil, err
	}
	ctrlPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ctrlTLS.Cert.Certificate[0]}))
	epKey, err := relay.LoadOrCreateFabricKey("")
	if err != nil {
		return nil, err
	}
	nodeID := epKey.NodeID
	certPEM, keyPEM, epFP, _, err := relay.GenerateP256PEM("magterm-endpoint-" + nodeID)
	if err != nil {
		return nil, err
	}
	ticket, ticketObj, err := relay.SignCompatJoinTicket(ctrlKey, normRelay, "", "owned", 0, 365*24*time.Hour)
	if err != nil {
		return nil, err
	}
	proofSig := hex.EncodeToString(ed25519.Sign(epKey.Priv, []byte("mpagent-v1|"+ctrlKey.PubHex+"|"+nodeID+"|"+ticketObj.Sig)))

	node, err := s.Store.AddNode(p, engine.NodeCreate{
		Name:        existing.Name,
		Label:       existing.Label,
		Mode:        "relay",
		URL:         normRelay,
		SSHIdentity: epFP,
		SSHConfig:   nodeID,
		DefaultCwd:  existing.DefaultCwd,
		Tags:        existing.Tags,
	})
	if err != nil {
		return nil, err
	}
	role := "terminal"
	if node.IsGateway() {
		role = "gateway"
	}
	jb := JoinBundle{
		Name:     node.Name,
		NodeID:   nodeID,
		Role:     role,
		Ticket:   ticket,
		EPPub:    epKey.PubHex,
		ProofSig: proofSig,
		CtrlPEM:  ctrlPEM,
		CtrlFP:   ctrlTLS.Fingerprint,
		CertPEM:  string(certPEM),
		KeyPEM:   string(keyPEM),
	}
	bundle := EncodeJoinBundle(jb)
	nativeBin2 := "magterm-agent"
	if jb.IsGatewayRole() {
		nativeBin2 = "magterm"
	}
	cmds := map[string]string{
		"native_cmd":  nativeBin2 + " join --autostart " + bundle,
		"install_cmd": buildInstallAndJoinCmdWithRole(bundle, normRelay, jb.Role),
	}
	for k, v := range buildPolyJoinScripts(jb, normRelay, bundle, s.Store.NearbyEnabled()) {
		cmds[k] = v
	}
	out := map[string]any{
		"name":    node.Name,
		"label":   node.Label,
		"node_id": nodeID,
		"relay":   normRelay,
		"bundle":  bundle,
		"role":    role,
	}
	for k, v := range cmds {
		out[k] = v
	}
	fmtCode, rawCode, expAt := MintShortJoin(s.Store.Dir, node.Name, node.Label, role, normRelay, cmds)
	if s.MCPIngress != nil {
		s.MCPIngress.Reconcile()
	}
	claimURL, irmCmd, curlCmd := s.buildShortJoinEndpoints(context.Background(), normRelay, rawCode)
	out["short_code"] = fmtCode
	out["short_code_raw"] = rawCode
	out["short_expires_at"] = expAt
	out["claim_url"] = claimURL
	out["irm_cmd"] = irmCmd
	out["curl_cmd"] = curlCmd
	return out, nil
}

func (s Server) registerRelayMesh(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/relay-settings", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		write(w, 200, map[string]any{"address": s.Store.RelayAddress()})
	}))
	mux.HandleFunc("PUT /api/v1/relay-settings", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Address string `json:"address"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		err := s.Store.SetRelayAddress(req.Address)
		if err == nil && s.MCPIngress != nil {
			s.MCPIngress.Reconcile()
		}
		respond(w, map[string]any{"address": s.Store.RelayAddress()}, err)
	}))
	mux.HandleFunc("POST /api/v1/relay/join", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			Name       string `json:"name"`
			Label      string `json:"label,omitempty"`
			Role       string `json:"role,omitempty"`
			Relay      string `json:"relay,omitempty"`
			DefaultCwd string `json:"default_cwd,omitempty"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		res, err := s.MintRelayJoinWithRole(p, req.Name, req.Label, req.Role, req.Relay, req.DefaultCwd)
		respond(w, res, err)
	}))
	mux.HandleFunc("POST /api/v1/relay/join/refresh", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		fmtCode, rawCode, expAt, normRelay, err := RefreshShortJoin(s.Store.Dir, req.Name)
		if err != nil {
			res, rErr := s.reissueRelayJoinForExistingNode(p, req.Name)
			if rErr != nil {
				fail(w, err)
				return
			}
			write(w, 200, res)
			return
		}
		if s.MCPIngress != nil {
			s.MCPIngress.Reconcile()
		}
		claimURL, irmCmd, curlCmd := s.buildShortJoinEndpoints(r.Context(), normRelay, rawCode)
		write(w, 200, map[string]any{
			"name":             req.Name,
			"short_code":       fmtCode,
			"short_code_raw":   rawCode,
			"short_expires_at": expAt,
			"claim_url":        claimURL,
			"irm_cmd":          irmCmd,
			"curl_cmd":         curlCmd,
		})
	}))
	mux.HandleFunc("POST /api/v1/relay/probe", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req struct {
			Address string `json:"address"`
			Save    bool   `json:"save,omitempty"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		h := relay.ProbeHealth(r.Context(), req.Address)
		if !h.Online {
			fail(w, errors.New(h.Message))
			return
		}
		if req.Save {
			if err := s.Store.SetRelayAddress(h.Address); err != nil {
				fail(w, err)
				return
			}
			if s.MCPIngress != nil {
				s.MCPIngress.Reconcile()
			}
		}
		write(w, 200, h)
	}))
	mux.HandleFunc("POST /api/v1/relay/deploy", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var req relayDeployInput
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		h, steps, err := s.deployRelayOverSSH(r.Context(), req)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "steps": steps})
			return
		}
		write(w, 200, map[string]any{"relay": h, "steps": steps})
	}))
}

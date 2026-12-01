package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

const JoinBundlePrefix = "mtjoin1_"

type JoinBundle struct {
	Seed   string `json:"s"`
	Ticket string `json:"t"`
	Name   string `json:"n"`
}

func EncodeJoinBundle(b JoinBundle) string {
	raw, _ := json.Marshal(b)
	return JoinBundlePrefix + base64.RawURLEncoding.EncodeToString(raw)
}

func DecodeJoinBundle(raw string) (JoinBundle, relay.FabricKey, relay.JoinTicket, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, JoinBundlePrefix) {
		return JoinBundle{}, relay.FabricKey{}, relay.JoinTicket{}, errors.New("无效接入凭证（须以 mtjoin1_ 开头）")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, JoinBundlePrefix))
	if err != nil {
		return JoinBundle{}, relay.FabricKey{}, relay.JoinTicket{}, errors.New("接入凭证编码损坏")
	}
	var jb JoinBundle
	if err := json.Unmarshal(b, &jb); err != nil {
		return JoinBundle{}, relay.FabricKey{}, relay.JoinTicket{}, errors.New("接入凭证格式无效")
	}
	seed, err := hex.DecodeString(jb.Seed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return JoinBundle{}, relay.FabricKey{}, relay.JoinTicket{}, errors.New("端点密钥无效")
	}
	epKey, err := relay.FabricKeyFromSeed(seed)
	if err != nil {
		return JoinBundle{}, relay.FabricKey{}, relay.JoinTicket{}, err
	}
	ticket, err := relay.ParseAndVerifyJoinTicket(jb.Ticket, false)
	if err != nil || ticket.EndpointPub != epKey.PubHex {
		return JoinBundle{}, relay.FabricKey{}, relay.JoinTicket{}, errors.New("接入签名校验失败")
	}
	return jb, epKey, ticket, nil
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

type singleConnListener struct {
	conn net.Conn
	once sync.Once
	done chan struct{}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() { c = l.conn })
	if c != nil {
		return &notifyCloseConn{Conn: c, closed: l.done}, nil
	}
	<-l.done
	return nil, net.ErrClosed
}
func (l *singleConnListener) Close() error {
	l.once.Do(func() { _ = l.conn.Close() })
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}
func (l *singleConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

type notifyCloseConn struct {
	net.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *notifyCloseConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		select {
		case <-c.closed:
		default:
			close(c.closed)
		}
	})
	return err
}

func ensureRemoteWorkspace(store *engine.Store) {
	home, _ := os.UserHomeDir()
	if home == "" || home == "/" {
		home = os.TempDir()
	}
	_, _ = store.AddWorkspace(engine.Admin, engine.Workspace{Name: "remote", Root: home})
}

func ServeRelayBundle(ctx context.Context, store *engine.Store, jb JoinBundle, onRevoke func()) error {
	_, epKey, _, err := DecodeJoinBundle(EncodeJoinBundle(jb))
	if err != nil {
		return err
	}
	ensureRemoteWorkspace(store)
	host, _ := os.Hostname()
	handler := Server{Store: store, AdminToken: "e2ee", AllowRemote: true}.Handler()
	return relay.RunPersistentAgent(ctx, epKey, jb.Ticket, jb.Name, host, runtime.GOOS, runtime.GOARCH, time.Time{}, func(sctx context.Context, conn net.Conn) error {
		ln := &singleConnListener{conn: conn, done: make(chan struct{})}
		srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			select {
			case <-sctx.Done():
				_ = ln.Close()
			case <-ln.done:
			}
		}()
		_ = srv.Serve(ln)
		return nil
	}, onRevoke)
}

func RunJoinedRelayAgent(ctx context.Context, store *engine.Store) {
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
		_ = ServeRelayBundle(ctx, store, jb, func() {
			_ = RemoveJoinedBundle(store.Dir)
		})
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (s Server) MintRelayJoin(p engine.Principal, name, label, relayOverride, defaultCwd string) (map[string]any, error) {
	if !p.Admin {
		return nil, engine.ErrDenied
	}
	relayURL := strings.TrimSpace(relayOverride)
	if relayURL == "" {
		relayURL = s.Store.RelayAddress()
	}
	if relayURL == "" {
		return nil, errors.New("请先配置公网中继地址")
	}
	normRelay, err := relay.ValidateAddress(relayURL)
	if err != nil {
		return nil, err
	}
	ctrlKey, err := s.Store.FabricKey()
	if err != nil {
		return nil, err
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	epKey, err := relay.FabricKeyFromSeed(seed)
	if err != nil {
		return nil, err
	}
	ticket, _, err := relay.SignJoinTicket(ctrlKey, normRelay, "", "owned", epKey.PubHex, 0, 365*24*time.Hour)
	if err != nil {
		return nil, err
	}
	node, err := s.Store.AddNode(p, engine.NodeCreate{
		Name:        name,
		Label:       label,
		Mode:        "relay",
		URL:         normRelay,
		SSHIdentity: epKey.PublicKeyID,
		SSHConfig:   epKey.NodeID,
		DefaultCwd:  defaultCwd,
	})
	if err != nil {
		return nil, err
	}
	jb := JoinBundle{Seed: hex.EncodeToString(seed), Ticket: ticket, Name: node.Name}
	bundle := EncodeJoinBundle(jb)
	out := map[string]any{
		"name":       node.Name,
		"label":      node.Label,
		"node_id":    epKey.NodeID,
		"relay":      normRelay,
		"bundle":     bundle,
		"native_cmd": "magterm join " + bundle + " --autostart",
	}
	for k, v := range buildPolyJoinScripts(jb, epKey, normRelay) {
		out[k] = v
	}
	return out, nil
}

func buildPolyJoinScripts(_ JoinBundle, _ relay.FabricKey, _ string) map[string]string {
	return nil
}

func (s Server) registerRelayMesh(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/relay-settings", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		addr := s.Store.RelayAddress()
		write(w, 200, map[string]any{"address": addr})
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
		respond(w, map[string]any{"address": s.Store.RelayAddress()}, err)
	}))
	mux.HandleFunc("POST /api/v1/relay/join", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			Name       string `json:"name"`
			Label      string `json:"label,omitempty"`
			Relay      string `json:"relay,omitempty"`
			DefaultCwd string `json:"default_cwd,omitempty"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, err)
			return
		}
		res, err := s.MintRelayJoin(p, req.Name, req.Label, req.Relay, req.DefaultCwd)
		respond(w, res, err)
	}))
}

package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

const DefaultEmbeddedRelayPort = 18444

type EmbeddedRelayConfig struct {
	Enabled    bool   `json:"enabled"`
	Port       int    `json:"port"`
	PublicHost string `json:"public_host,omitempty"`
}

type EmbeddedRelayStatus struct {
	Enabled      bool   `json:"enabled"`
	Port         int    `json:"port"`
	ListenAddr   string `json:"listen_addr,omitempty"`
	PublicHost   string `json:"public_host,omitempty"`
	DetectedHost string `json:"detected_host,omitempty"`
	Pin          string `json:"pin,omitempty"`
	URL          string `json:"url,omitempty"`
	OnlineAgents int    `json:"online_agents"`
}

// EmbeddedRelay hosts a zero-DB TLS 1.3 #pk_-pinned blind relay directly inside
// magterm serve (Scenario 3: local machine has public IP / port-forwarding, remote has no public IP or SSH).
type EmbeddedRelay struct {
	mu        sync.Mutex
	dir       string
	hub       *relay.Hub
	tlsMgr    *relay.ManagedTLS
	cfg       EmbeddedRelayConfig
	listener  net.Listener
	server    *http.Server
	scopedMCP http.Handler
}

func (er *EmbeddedRelay) BindScopedMCP(h http.Handler) {
	er.mu.Lock()
	er.scopedMCP = h
	er.mu.Unlock()
}

func (er *EmbeddedRelay) combinedHandler() http.Handler {
	_ = os.MkdirAll(filepath.Join(er.dir, "dl"), 0755)
	relayHandler := er.hub.HTTPHandlerWithStatic(engine.Version, filepath.Join(er.dir, "dl"))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		er.mu.Lock()
		scoped := er.scopedMCP
		er.mu.Unlock()
		p := r.URL.Path
		if scoped != nil && !strings.Contains(p, "/mcp/in_") && !strings.Contains(p, "/m/in_") && (p == "/j" || strings.HasPrefix(p, "/j/") || p == "/m" || strings.HasPrefix(p, "/m/") || p == "/mcp" ||
			strings.HasPrefix(p, "/mcp/mt_") ||
			strings.HasPrefix(p, "/mcp/oauth/") ||
			strings.HasPrefix(p, "/mcp/.well-known/") ||
			strings.HasPrefix(p, "/oauth/") ||
			strings.HasPrefix(p, "/.well-known/")) {
			scoped.ServeHTTP(w, r)
			return
		}
		relayHandler.ServeHTTP(w, r)
	})
}

func NewEmbeddedRelay(stateDir string) *EmbeddedRelay {
	er := &EmbeddedRelay{
		dir: stateDir,
		hub: relay.NewHub(),
		cfg: EmbeddedRelayConfig{Port: DefaultEmbeddedRelayPort},
	}
	if raw, err := os.ReadFile(er.configPath()); err == nil {
		_ = json.Unmarshal(raw, &er.cfg)
	}
	if er.cfg.Port <= 0 || er.cfg.Port > 65535 {
		er.cfg.Port = DefaultEmbeddedRelayPort
	}
	return er
}

func (er *EmbeddedRelay) configPath() string { return filepath.Join(er.dir, "embedded_relay.json") }
func (er *EmbeddedRelay) tlsDir() string     { return filepath.Join(er.dir, "relay-tls") }

func detectPrimaryIP() string {
	if c, err := net.DialTimeout("udp", "8.8.8.8:80", 400*time.Millisecond); err == nil {
		addr, _ := c.LocalAddr().(*net.UDPAddr)
		_ = c.Close()
		if addr != nil && addr.IP != nil && !addr.IP.IsLoopback() {
			return addr.IP.String()
		}
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP != nil && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			return ipnet.IP.String()
		}
	}
	return "127.0.0.1"
}

func (er *EmbeddedRelay) ensureTLS() (*relay.ManagedTLS, error) {
	if er.tlsMgr != nil {
		return er.tlsMgr, nil
	}
	m, err := relay.OpenManagedTLS(er.tlsDir())
	if err != nil {
		return nil, err
	}
	er.tlsMgr = m
	return m, nil
}

func (er *EmbeddedRelay) RestoreIfEnabled() error {
	er.mu.Lock()
	en := er.cfg.Enabled
	port := er.cfg.Port
	host := er.cfg.PublicHost
	er.mu.Unlock()
	if !en {
		return nil
	}
	_, err := er.Configure(true, port, host)
	return err
}

func (er *EmbeddedRelay) StartFromFlag(addr string) (EmbeddedRelayStatus, error) {
	h, pStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return EmbeddedRelayStatus{}, err
	}
	port, err := strconv.Atoi(pStr)
	if err != nil || port < 0 || port > 65535 {
		return EmbeddedRelayStatus{}, errors.New("无效内置中继端口")
	}
	pubHost := strings.TrimSpace(h)
	if pubHost == "0.0.0.0" || pubHost == "::" {
		pubHost = ""
	}
	return er.Configure(true, port, pubHost)
}

func (er *EmbeddedRelay) Configure(enabled bool, port int, publicHost string) (EmbeddedRelayStatus, error) {
	er.mu.Lock()
	defer er.mu.Unlock()

	if port < 0 || port > 65535 {
		return EmbeddedRelayStatus{}, errors.New("端口号须在 1–65535 之间")
	}
	if port == 0 && !enabled {
		port = er.cfg.Port
	}
	publicHost = strings.TrimSpace(publicHost)
	if strings.ContainsAny(publicHost, "/?# \t\r\n") {
		return EmbeddedRelayStatus{}, errors.New("公网 IP 或主机名格式无效（无需填写 https:// 或端口）")
	}

	needRestart := !enabled || er.listener == nil || (port > 0 && port != er.cfg.Port)
	if needRestart && er.server != nil {
		oldSrv, oldLn := er.server, er.listener
		er.server, er.listener = nil, nil
		_ = oldLn.Close()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = oldSrv.Shutdown(ctx)
		}()
	}

	if enabled {
		m, err := er.ensureTLS()
		if err != nil {
			return EmbeddedRelayStatus{}, err
		}
		if er.listener == nil {
			bindPort := port
			if bindPort == 0 && er.cfg.Port > 0 && port != 0 {
				bindPort = er.cfg.Port
			}
			rawLn, err := net.Listen("tcp", fmt.Sprintf(":%d", bindPort))
			if err != nil {
				return EmbeddedRelayStatus{}, fmt.Errorf("监听内置中继端口失败: %w", err)
			}
			actualPort := rawLn.Addr().(*net.TCPAddr).Port
			tlsLn := tls.NewListener(rawLn, m.Config())
			srv := &http.Server{
				Handler:           er.combinedHandler(),
				ReadHeaderTimeout: 5 * time.Second,
				MaxHeaderBytes:    32 << 10,
			}
			er.listener = tlsLn
			er.server = srv
			er.cfg.Port = actualPort
			go func() {
				_ = srv.Serve(tlsLn)
			}()
		}
	}

	er.cfg.Enabled = enabled
	if port > 0 {
		er.cfg.Port = port
	}
	er.cfg.PublicHost = publicHost
	if raw, err := json.Marshal(er.cfg); err == nil {
		_ = os.MkdirAll(er.dir, 0700)
		_ = os.WriteFile(er.configPath(), append(raw, '\n'), 0600)
	}
	return er.statusLocked(), nil
}

func (er *EmbeddedRelay) Close() {
	_, _ = er.Configure(false, er.cfg.Port, er.cfg.PublicHost)
}

func (er *EmbeddedRelay) Status() EmbeddedRelayStatus {
	er.mu.Lock()
	defer er.mu.Unlock()
	return er.statusLocked()
}

func (er *EmbeddedRelay) statusLocked() EmbeddedRelayStatus {
	detected := detectPrimaryIP()
	host := er.cfg.PublicHost
	if host == "" {
		host = detected
	}
	st := EmbeddedRelayStatus{
		Enabled:      er.listener != nil,
		Port:         er.cfg.Port,
		PublicHost:   er.cfg.PublicHost,
		DetectedHost: detected,
		OnlineAgents: er.hub.TotalOnlineAgents(),
	}
	if m, err := er.ensureTLS(); err == nil {
		st.Pin = m.Pin()
	}
	if er.listener != nil {
		st.ListenAddr = er.listener.Addr().String()
		if _, pStr, err := net.SplitHostPort(st.ListenAddr); err == nil {
			if p, e := strconv.Atoi(pStr); e == nil && p > 0 {
				st.Port = p
			}
		}
		if st.Pin != "" && host != "" {
			st.URL = "https://" + net.JoinHostPort(host, strconv.Itoa(st.Port)) + "#" + st.Pin
		}
	}
	return st
}

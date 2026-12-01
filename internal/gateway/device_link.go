package gateway

import (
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
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"magterm/internal/engine"
)

const deviceLinkPrefix = "/api/v1/device-link/"
const linkJSONLimit = 12 << 20

// Only these three handlers are also available on the scoped ingress. They
// accept device credentials, never a local administrator credential.
func registerDeviceLinkIngress(mux *http.ServeMux, store *engine.Store) {
	mux.HandleFunc("GET "+deviceLinkPrefix+"health", func(w http.ResponseWriter, r *http.Request) { write(w, 200, map[string]string{"device_link": "1"}) })

	mux.HandleFunc("POST "+deviceLinkPrefix+"claim", func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			engine.AssistancePolicy
			Name, Code, Secret, Role string
		}
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		role, e := store.ClaimDevicePolicy(v.Name, v.Code, v.Secret, v.Role, v.AssistancePolicy)
		respond(w, map[string]string{"role": role}, e)
	})
	authenticate := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			fail(w, engine.ErrDenied)
			return "", false
		}
		key, e := store.CallbackIdentity(r.PathValue("name"), token)
		if e != nil {
			fail(w, e)
			return "", false
		}
		store.TouchCallbackAssistance(r.PathValue("name"), key)
		return key, true
	}
	mux.HandleFunc("POST "+deviceLinkPrefix+"{name}/pull", func(w http.ResponseWriter, r *http.Request) {
		key, ok := authenticate(w, r)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		req, e := store.Callbacks.Pull(ctx, key)
		if errors.Is(e, context.DeadlineExceeded) || errors.Is(e, context.Canceled) {
			if current, ok := authenticate(w, r); !ok {
				return
			} else if current != key {
				fail(w, engine.ErrDenied)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if e != nil {
			fail(w, e)
			return
		}
		if current, ok := authenticate(w, r); !ok {
			return
		} else if current != key {
			fail(w, engine.ErrDenied)
			return
		}
		write(w, 200, req)
	})
	mux.HandleFunc("POST "+deviceLinkPrefix+"{name}/alive", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authenticate(w, r); !ok {
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST "+deviceLinkPrefix+"{name}/leave", func(w http.ResponseWriter, r *http.Request) {
		key, ok := authenticate(w, r)
		if !ok {
			return
		}
		e := store.EndAssistance(r.PathValue("name"), key)
		respond(w, map[string]bool{"ended": e == nil}, e)
	})
	mux.HandleFunc("POST "+deviceLinkPrefix+"{name}/result", func(w http.ResponseWriter, r *http.Request) {
		key, ok := authenticate(w, r)
		if !ok {
			return
		}
		var v engine.CallbackResult
		b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, linkJSONLimit))
		if e == nil {
			e = decodeBytes(b, &v)
		}
		if e != nil {
			fail(w, e)
			return
		}
		respond(w, map[string]bool{"received": true}, store.Callbacks.Result(key, v))
	})
}

func (s Server) registerDeviceInvites(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/device-invites", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		v, e := s.Store.DeviceInvites(p)
		respond(w, v, e)
	}))

	mux.HandleFunc("POST /api/v1/device-invites", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var v struct {
			engine.AssistancePolicy
			Name, Label, Role, Hub, RelayAddr, Transport string
		}
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		var hub string
		var invite engine.DeviceInvite
		var e error
		if v.Transport == "relay" && strings.TrimSpace(v.Hub) != "" {
			fail(w, errors.New("公网中继路径不能填写直连回连地址"))
			return
		}
		addr, e := s.invitationCarrier(v.Transport, v.RelayAddr)
		if e != nil {
			fail(w, e)
			return
		}
		if addr != "" && strings.TrimSpace(v.Hub) == "" {
			invite, hub, e = s.makeRelayInvitePolicy(r.Context(), p, v.Name, v.Label, v.Role, addr, v.AssistancePolicy)
		} else {
			hub, e = s.inviteHub(v.Hub)
			if e == nil {
				invite, e = s.Store.CreateDeviceInvitePolicy(p, v.Name, v.Label, v.Role, v.AssistancePolicy)
			}
		}
		if e != nil {
			fail(w, e)
			return
		}
		respond(w, struct {
			engine.DeviceInvite
			Command    string `json:"command"`
			Invitation string `json:"invitation"`
			Hub        string `json:"hub"`
		}{invite, deviceBootstrap(hub, invite), EncodeInvitation(hub, invite), func() string {
			if strings.HasPrefix(hub, relayBundlePrefix) {
				return addr
			}
			return hub
		}()}, nil)
	}))
	mux.HandleFunc("DELETE /api/v1/device-invites/{name}", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var v struct{ Code string }
		if r.ContentLength != 0 {
			if e := decode(w, r, &v); e != nil {
				fail(w, e)
				return
			}
		}
		registered, e := s.Store.CancelPendingInvite(p, r.PathValue("name"), v.Code)
		respond(w, map[string]bool{"revoked": e == nil && !registered, "registered": registered}, e)
	}))
}

func ValidateLinkHub(raw string) (string, error) {
	u, e := url.Parse(strings.TrimSpace(raw))
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("请填写可达的 HTTPS 网关入口（无路径）")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()) != nil && net.ParseIP(u.Hostname()).IsLoopback())) {
		return "", errors.New("跨网络邀请必须使用 HTTPS；HTTP 仅允许本机测试")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

type DeviceLink struct {
	engine.AssistancePolicy
	Name          string `json:"name"`
	Hub           string `json:"hub"`
	Role          string `json:"role"`
	Secret        string `json:"secret"`
	Enrolled      bool   `json:"enrolled"`
	RelayCode     string `json:"relay_code,omitempty"`
	RelayNextSeed string `json:"relay_next_seed,omitempty"`
}

func linkPath(dir, name string) (string, error) {
	if len(name) == 0 || len(name) > 64 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
		return "", errors.New("设备标识无效")
	}
	return filepath.Join(dir, "device-links", name+".json"), nil
}

// Persist only a digest of the revoked binding. A same-name replacement
// with a different credential is not affected. Do not delete or overwrite a
// possibly concurrently renewed link file.
func revokedLinkPath(dir string, v DeviceLink) string {
	h := sha256.Sum256([]byte(v.Name + "\x00" + v.Secret))
	return filepath.Join(dir, "device-links", "revoked", hex.EncodeToString(h[:]))
}
func linkRevoked(dir string, v DeviceLink) bool {
	_, e := os.Stat(revokedLinkPath(dir, v))
	// Unexpected storage errors fail closed.
	return !errors.Is(e, os.ErrNotExist)
}
func persistLinkRevocation(dir string, v DeviceLink) error {
	file := revokedLinkPath(dir, v)
	if e := os.MkdirAll(filepath.Dir(file), 0700); e != nil {
		return e
	}
	f, e := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(e, os.ErrExist) {
		return nil
	}
	if e != nil {
		return e
	}
	defer f.Close()
	if e = f.Sync(); e != nil {
		return e
	}
	// Directory sync makes creation durable where supported.
	parent, e := os.Open(filepath.Dir(file))
	if e != nil {
		return e
	}
	defer parent.Close()
	return parent.Sync()
}

func writeDeviceLink(file string, v DeviceLink) error {
	if e := os.MkdirAll(filepath.Dir(file), 0700); e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(file), ".link-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	e = json.NewEncoder(f).Encode(v)
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), file)
}
func readDeviceLink(file string) (DeviceLink, error) {
	var v DeviceLink
	info, e := os.Lstat(file)
	if e != nil {
		return v, e
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return v, errors.New("设备连接配置权限不安全")
	}
	b, e := os.ReadFile(file)
	if e != nil {
		return v, e
	}
	e = json.Unmarshal(b, &v)
	return v, e
}
func linkClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func linkPOST(ctx context.Context, c *http.Client, endpoint, token string, input any, output any) (int, error) {
	var body []byte
	if input != nil {
		var e error
		body, e = json.Marshal(input)
		if e != nil {
			return 0, e
		}
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if e != nil {
		return 0, e
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, e := c.Do(req)
	if e != nil {
		return 0, e
	}
	defer resp.Body.Close()
	if resp.StatusCode == 204 {
		return 204, nil
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, linkJSONLimit+1))
	if e != nil {
		return resp.StatusCode, e
	}
	if len(b) > linkJSONLimit {
		return resp.StatusCode, errors.New("回连数据过大")
	}
	if resp.StatusCode != 200 {
		return resp.StatusCode, fmt.Errorf("连接被拒绝 (HTTP %d)", resp.StatusCode)
	}
	if output != nil {
		e = json.Unmarshal(b, output)
	}
	return resp.StatusCode, e
}

// Join is explicit on the device, uses a new device-only secret, and does not
// send the remote machine's administrator credential to the inviting hub.
func EnrollDeviceLink(ctx context.Context, dir, hub, name, role, code string) error {
	return enrollDeviceLinkPolicy(ctx, dir, hub, name, role, code, engine.AssistancePolicy{})
}
func enrollDeviceLinkPolicy(ctx context.Context, dir, hub, name, role, code string, policy engine.AssistancePolicy) error {
	policy, e := policy.Normalize(role)
	if e != nil {
		return e
	}

	if strings.HasPrefix(hub, relayBundlePrefix) {
		return enrollRelayLinkPolicy(dir, hub, name, role, code, policy)
	}
	hub, e = ValidateLinkHub(hub)
	if e != nil {
		return e
	}
	if role != "terminal" && role != "gateway" {
		return errors.New("请选择 terminal 或 gateway")
	}
	file, e := linkPath(dir, name)
	if e != nil {
		return e
	}
	v, e := readDeviceLink(file)
	if errors.Is(e, os.ErrNotExist) {
		secret, er := engine.Random(32)
		if er != nil {
			return er
		}
		v = DeviceLink{AssistancePolicy: policy, Name: name, Hub: hub, Role: role, Secret: secret}
		if e = writeDeviceLink(file, v); e != nil {
			return e
		}
	} else if e != nil {
		return e
	}
	savedPolicy, pe := v.AssistancePolicy.Normalize(v.Role)
	if pe != nil || savedPolicy != policy || v.Hub != hub || v.Role != role || v.Name != name {
		return errors.New("已有不同的连接配置，请先断开")
	}
	if linkRevoked(dir, v) {
		return errors.New("此设备连接已撤销，请先断开旧连接再接受新邀请")
	}
	if v.Enrolled {
		return nil
	}
	var result struct {
		Role string `json:"role"`
	}
	wirePolicy := policy
	if !policy.Temporary() {
		wirePolicy = engine.AssistancePolicy{}
	}
	_, e = linkPOST(ctx, linkClient(15*time.Second), hub+deviceLinkPrefix+"claim", "", struct {
		engine.AssistancePolicy
		Name, Code, Secret, Role string
	}{wirePolicy, name, code, v.Secret, role}, &result)
	if e != nil {
		return e
	}
	if result.Role != role {
		return errors.New("邀请角色不一致，未启用连接")
	}
	v.Enrolled = true
	return writeDeviceLink(file, v)
}
func RemoveDeviceLink(dir, name string) error {
	file, e := linkPath(dir, name)
	if e != nil {
		return e
	}
	return os.Remove(file)
}

// The local administrator token is injected only for this fixed local API.
// A terminal cannot use the management API or route explicitly to another node.
func allowedLinkRequest(role string, r engine.CallbackRequest) bool {
	u, e := url.ParseRequestURI(r.Path)
	if e != nil || u.IsAbs() || !strings.HasPrefix(u.Path, "/api/v1/") || path.Clean(u.Path) != u.Path || u.RawPath != "" {
		return false
	}
	if r.Method != "GET" && r.Method != "POST" && r.Method != "PATCH" && r.Method != "DELETE" {
		return false
	}
	p := strings.TrimPrefix(u.Path, "/api/v1/")
	gateway := role == "gateway"
	switch {
	case p == "device-invites" || strings.HasPrefix(p, "device-invites/"):
		if !gateway {
			return false
		}
		if p == "device-invites" && r.Method == "POST" {
			var v struct{ Role string }
			if json.Unmarshal(r.Body, &v) != nil || v.Role != "terminal" {
				return false
			}
		}
		if p == "device-invites" && r.Method != "GET" && r.Method != "POST" {
			return false
		}
		if strings.HasPrefix(p, "device-invites/") && (r.Method != "DELETE" || len(strings.Split(p, "/")) != 2) {
			return false
		}
	case p == "device-setup":
		if !gateway || r.Method != "POST" {
			return false
		}
		var v deviceSetupInput
		if json.Unmarshal(r.Body, &v) != nil || v.Role != "terminal" {
			return false
		}
	case strings.HasPrefix(p, "delegated-tools/"):
		parts := strings.Split(p, "/")
		if r.Method != "POST" || len(parts) != 3 || (!gateway && parts[1] != "local") {
			return false
		}
	case strings.HasPrefix(p, "routed-tools/"):
		if !gateway || r.Method != "POST" || len(strings.Split(p, "/")) != 3 {
			return false
		}
	case p == "runtime", p == "nodes/telemetry":
		if r.Method != "GET" {
			return false
		}
	case p == "workspaces", strings.HasPrefix(p, "workspaces/"), p == "jobs", strings.HasPrefix(p, "jobs/"), p == "sessions":
		if !gateway && (strings.HasPrefix(p, "jobs/") || r.Method != "GET") {
			return false
		}
	case p == "nodes", strings.HasPrefix(p, "nodes/"):
		if !gateway {
			return false
		}
		// This link manages only SSH child registrations, never further invites,
		// credentials or host privilege settings.
		parts := strings.Split(p, "/")
		if len(parts) > 2 {
			return false
		}
		if r.Method == "POST" || r.Method == "PATCH" {
			var n engine.NodeCreate
			if json.Unmarshal(r.Body, &n) != nil || !(n.Mode == "ssh" || n.Mode == "reliable_ssh" || (r.Method == "PATCH" && n.Mode == "callback_terminal")) || n.Token != "" {
				return false
			}
		}
	case strings.HasPrefix(p, "tools/"):
		if r.Method != "POST" {
			return false
		}
		switch strings.TrimPrefix(p, "tools/") {
		case "exec", "session", "io", "jobs", "nodes":
		default:
			return false
		}
	default:
		return false
	}
	if !gateway {
		for _, n := range u.Query()["node"] {
			if n != "" && n != "local" {
				return false
			}
		}
		if len(r.Body) > 0 {
			var v map[string]json.RawMessage
			if json.Unmarshal(r.Body, &v) != nil {
				return false
			}
			if raw, ok := v["node"]; ok {
				var n string
				if json.Unmarshal(raw, &n) != nil || (n != "" && n != "local") {
					return false
				}
			}
		}
		if p == "tools/nodes" {
			return false
		}
	}
	return true
}
func executeLinkRequest(ctx context.Context, c *http.Client, base, admin, role string, v engine.CallbackRequest) engine.CallbackResult {
	res := engine.CallbackResult{ID: v.ID, Status: 403, Body: []byte(`{"error":"设备连接未授权此操作"}`)}
	if !allowedLinkRequest(role, v) {
		return res
	}
	targetPath := v.Path
	if role == "terminal" && strings.HasPrefix(targetPath, "/api/v1/tools/") {
		targetPath = strings.Replace(targetPath, "/api/v1/tools/", "/api/v1/terminal-tools/", 1)
	}
	req, e := http.NewRequestWithContext(ctx, v.Method, base+targetPath, bytes.NewReader(v.Body))
	if e != nil {
		return res
	}
	req.Header.Set("Authorization", "Bearer "+admin)
	req.Header.Set("Content-Type", "application/json")
	resp, e := c.Do(req)
	if e != nil {
		res.Status = 502
		res.Body = []byte(`{"error":"本机执行结果未知；不自动重放"}`)
		return res
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, engine.CallbackBodyLimit+1))
	if e != nil || len(b) > engine.CallbackBodyLimit {
		res.Status = 502
		res.Body = []byte(`{"error":"设备输出超过限制或读取失败"}`)
		return res
	}
	res.Status = resp.StatusCode
	res.Body = b
	return res
}
func runDeviceLink(ctx context.Context, v DeviceLink, dir, base, admin string) {
	runDeviceLinkHooks(ctx, v, dir, base, admin, nil)
}
func runDeviceLinkHooks(ctx context.Context, v DeviceLink, dir, base, admin string, hooks *assistanceHooks) {
	if strings.HasPrefix(v.Hub, relayBundlePrefix) {
		if hooks != nil {
			hooks.wg.Add(1)
		}
		go func() {
			if hooks != nil {
				defer hooks.wg.Done()
			}
			runRelayEndpointHooks(ctx, v, dir, base, admin, hooks)
		}()
		return
	}
	endpoint := v.Hub + deviceLinkPrefix + url.PathEscape(v.Name)
	poll := linkClient(22 * time.Second)
	local := linkClient(35 * time.Second)
	if hooks != nil {
		local = hooks.client
	}
	// A separate temporary-control heartbeat observes revocation even if both
	// execution workers are occupied. It has no execution privileges itself.
	if hooks != nil {
		hooks.wg.Add(1)
		go func() {
			defer hooks.wg.Done()
			tick := time.NewTicker(3 * time.Second)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				c, stop := context.WithTimeout(ctx, 3*time.Second)
				status, e := linkPOST(c, poll, endpoint+"/alive", v.Secret, nil, nil)
				stop()
				if status == 401 || status == 403 {
					hooks.stop()
					return
				}
				if e == nil && status == 204 {
					hooks.touch()
				}
			}
		}()
	}
	// Two outbound workers allow io/stop to run alongside an active command.
	for range 2 {
		if hooks != nil {
			hooks.wg.Add(1)
		}
		go func() {
			if hooks != nil {
				defer hooks.wg.Done()
			}
			for ctx.Err() == nil {
				var req engine.CallbackRequest
				status, e := linkPOST(ctx, poll, endpoint+"/pull", v.Secret, nil, &req)
				if status == 403 || status == 401 {
					if hooks != nil {
						hooks.stop()
					}
					return
				}
				if e != nil {
					select {
					case <-ctx.Done():
						return
					case <-time.After(2 * time.Second):
					}
					continue
				}
				if hooks != nil {
					hooks.touch()
				}
				if status == 204 {
					continue
				}
				if req.ID == "" {
					continue
				}
				result := executeLinkRequest(ctx, local, base, admin, v.Role, req)
				// The delivery is never re-executed, even if the result is lost.
				_, _ = linkPOST(ctx, poll, endpoint+"/result", v.Secret, result, nil)
			}
		}()
	}
}

// Existing service owns the links; no second daemon or hidden launch item.
func RunDeviceLinks(ctx context.Context, store *engine.Store, base, admin string) {
	dir := store.Dir
	type running struct {
		v      DeviceLink
		cancel context.CancelFunc
	}
	live := map[string]running{}
	defer func() {
		for _, r := range live {
			r.cancel()
		}
	}()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		files, _ := filepath.Glob(filepath.Join(dir, "device-links", "*.json"))
		current := map[string]DeviceLink{}
		for _, f := range files {
			v, e := readDeviceLink(f)
			if e != nil || !v.Enrolled || len(v.Secret) != 64 || v.Temporary() || linkRevoked(dir, v) {
				continue
			}
			if v.Role != "terminal" && v.Role != "gateway" {
				continue
			}
			if strings.HasPrefix(v.Hub, relayBundlePrefix) {
				if _, _, _, e := parseRelayBundle(v.Hub); e != nil {
					continue
				}
				current[f] = v
				continue
			}
			h, e := ValidateLinkHub(v.Hub)
			if e != nil || h != v.Hub {
				continue
			}
			current[f] = v
		}
		for f, r := range live {
			if v, ok := current[f]; !ok || v != r.v {
				r.cancel()
				delete(live, f)
			}
		}
		for f, v := range current {
			if _, ok := live[f]; ok {
				continue
			}
			// Fresh devices get a useful default working directory, without
			// changing any existing directory configuration.
			if _, e := store.Workspace(engine.Admin, "remote"); errors.Is(e, engine.ErrNotFound) {
				home, err := os.UserHomeDir()
				if err != nil {
					continue
				}
				if _, err = store.AddWorkspace(engine.Admin, engine.Workspace{Name: "remote", Root: home, Shell: true}); err != nil {
					continue
				}
			}
			c, cancel := context.WithCancel(ctx)
			live[f] = running{v: v, cancel: cancel}
			runDeviceLink(c, v, dir, base, admin)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

package gateway

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"magterm/internal/engine"
	"magterm/internal/relay"
)

const relayBundlePrefix = "mtr_"

type relayBundle struct{ Ticket, Seed string }

func parseRelayBundle(raw string) (relayBundle, relay.JoinTicket, relay.FabricKey, error) {
	var b relayBundle
	var t relay.JoinTicket
	var k relay.FabricKey
	if !strings.HasPrefix(raw, relayBundlePrefix) || len(raw) > 4096 {
		return b, t, k, errors.New("无效网关邀请")
	}
	data, e := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(raw, relayBundlePrefix))
	if e != nil {
		return b, t, k, e
	}
	if e = json.Unmarshal(data, &b); e != nil {
		return b, t, k, e
	}
	t, e = relay.ParseAndVerifyJoinTicket(b.Ticket, false)
	if e != nil {
		return b, t, k, e
	}
	if _, e = relay.ValidateAddress(t.Gateway); e != nil {
		return b, t, k, e
	}
	seed, e := hex.DecodeString(b.Seed)
	if e != nil {
		return b, t, k, e
	}
	k, e = relay.FabricKeyFromSeed(seed)
	if e != nil {
		return b, t, k, e
	}
	if k.PubHex != t.EndpointPub {
		return b, t, k, engine.ErrDenied
	}
	return b, t, k, nil
}
func (s Server) relayAddress() string {
	b, e := os.ReadFile(filepath.Join(s.Store.Dir, "device-relay"))
	if e != nil {
		return ""
	}
	v, e := relay.ValidateAddress(strings.TrimSpace(string(b)))
	if e != nil {
		return ""
	}
	return v
}

// An explicit wizard route must never silently use another carrier.
// Empty transport retains the legacy API's automatic selection.
func (s Server) invitationCarrier(transport, address string) (string, error) {
	switch transport {
	case "direct":
		return "", nil
	case "", "relay":
		if address == "" {
			address = s.relayAddress()
		}
		if transport == "relay" && address == "" {
			return "", errors.New("请先配置公网中继")
		}
		return address, nil
	default:
		return "", errors.New("无效连接路径")
	}
}
func probeRelay(ctx context.Context, addr string) (engine.RelayStatus, error) {
	start := time.Now()
	v := engine.RelayStatus{Address: addr, State: "offline", ObservedAt: start.UnixMilli()}
	fail := func(e error) (engine.RelayStatus, error) { v.Message = e.Error(); return v, e }
	client, base, e := relay.HTTPClient(addr, 4*time.Second)
	if e != nil {
		return fail(e)
	}
	r, e := http.NewRequestWithContext(ctx, "GET", base+"/healthz", nil)
	if e != nil {
		return fail(e)
	}
	resp, e := client.Do(r)
	if e != nil {
		return fail(errors.New("中继网关不可达或 HTTPS 身份验证失败"))
	}
	defer resp.Body.Close()
	var health struct{ Role, Status, Version string }
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&health) != nil || health.Role != "magterm-relay" || health.Status != "ok" {
		return fail(errors.New("地址不是兼容的 Magterm 中继网关"))
	}
	v.Online = true
	v.State = "online"
	v.LatencyMS = time.Since(start).Milliseconds()
	v.Version = health.Version
	return v, nil
}
func checkRelay(ctx context.Context, addr string) error { _, e := probeRelay(ctx, addr); return e }
func (s Server) observeRelay(ctx context.Context, addr string) (engine.RelayStatus, error) {
	v, e := probeRelay(ctx, addr)
	if s.relayAddress() == addr {
		s.Store.RelayStatus.Remember(v)
	}
	return v, e
}
func (s Server) makeRelayInvite(ctx context.Context, p engine.Principal, name, label, role, addr string) (engine.DeviceInvite, string, error) {
	return s.makeRelayInvitePolicy(ctx, p, name, label, role, addr, engine.AssistancePolicy{})
}
func (s Server) makeRelayInvitePolicy(ctx context.Context, p engine.Principal, name, label, role, addr string, policy engine.AssistancePolicy) (engine.DeviceInvite, string, error) {
	var inv engine.DeviceInvite
	addr, e := relay.ValidateAddress(addr)
	if e != nil {
		return inv, "", e
	}
	if e = checkRelay(ctx, addr); e != nil {
		return inv, "", e
	}
	ctrl, e := relay.LoadOrCreateFabricKey("")
	if e != nil {
		return inv, "", e
	}
	ep, e := relay.LoadOrCreateFabricKey("")
	if e != nil {
		return inv, "", e
	}
	ticket, _, e := relay.SignJoinTicket(ctrl, addr, "", "enroll", ep.PubHex, 0, 10*time.Minute)
	if e != nil {
		return inv, "", e
	}
	inv, e = s.Store.CreateDeviceInvitePolicy(p, name, label, role, policy)
	if e != nil {
		return inv, "", e
	}
	v := engine.RelayDevice{Name: name, Role: role, Address: addr, ControllerSeed: hex.EncodeToString(ctrl.Seed), EndpointID: ep.NodeID, EndpointPin: ep.PublicKeyID, Expires: inv.Expires}
	if e = s.Store.SaveRelayDevice(v, inv.Code); e != nil {
		_, _ = s.Store.CancelPendingInvite(p, name, inv.Code)
		return inv, "", e
	}
	raw, e := json.Marshal(relayBundle{Ticket: ticket, Seed: hex.EncodeToString(ep.Seed)})
	if e != nil {
		return inv, "", e
	}
	return inv, relayBundlePrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}
func enrollRelayLink(dir, raw, name, role, code string) error {
	return enrollRelayLinkPolicy(dir, raw, name, role, code, engine.AssistancePolicy{})
}
func enrollRelayLinkPolicy(dir, raw, name, role, code string, policy engine.AssistancePolicy) error {
	b, t, _, e := parseRelayBundle(raw)
	if e != nil {
		return e
	}
	if role != "terminal" && role != "gateway" || len(code) != 48 {
		return engine.ErrDenied
	}
	file, e := linkPath(dir, name)
	if e != nil {
		return e
	}
	if v, e := readDeviceLink(file); e == nil {
		if linkRevoked(dir, v) {
			return errors.New("此设备连接已撤销，请先断开旧连接再接受新邀请")
		}
		saved, err := v.AssistancePolicy.Normalize(v.Role)
		want, pe := policy.Normalize(role)
		if err == nil && pe == nil && v.Hub == raw && v.Name == name && v.Role == role && v.Enrolled && saved == want {
			return nil
		}
		return errors.New("已有不同的连接配置，请先断开")
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if _, e = relay.ParseAndVerifyJoinTicket(b.Ticket, true); e != nil {
		return e
	}
	if t.Mode != "enroll" {
		return engine.ErrDenied
	}
	secret, e := engine.Random(32)
	if e != nil {
		return e
	}
	next, e := relay.LoadOrCreateFabricKey("")
	if e != nil {
		return e
	}
	return writeDeviceLink(file, DeviceLink{AssistancePolicy: policy, Name: name, Hub: raw, Role: role, Secret: secret, Enrolled: true, RelayCode: code, RelayNextSeed: hex.EncodeToString(next.Seed)})
}
func runRelayEndpoint(ctx context.Context, v DeviceLink, dir, base, admin string) {
	runRelayEndpointHooks(ctx, v, dir, base, admin, nil)
}
func runRelayEndpointHooks(ctx context.Context, v DeviceLink, dir, base, admin string, hooks *assistanceHooks) {
	b, currentTicket, key, e := parseRelayBundle(v.Hub)
	if e != nil {
		return
	}
	if linkRevoked(dir, v) {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	host, _ := os.Hostname()
	local := linkClient(35 * time.Second)
	if hooks != nil {
		local = hooks.client
	}
	deadline := time.Time{}
	if hooks != nil {
		deadline = hooks.deadline
	}
	_ = relay.RunPersistentAgent(ctx, key, b.Ticket, v.Name, host, runtime.GOOS, runtime.GOARCH, deadline, func(c context.Context, conn net.Conn) error {
		defer conn.Close()
		stop := context.AfterFunc(c, func() { conn.Close() })
		defer stop()
		_ = conn.SetDeadline(time.Now().Add(40 * time.Second))
		var req engine.CallbackRequest
		if e := json.NewDecoder(io.LimitReader(conn, 12<<20)).Decode(&req); e != nil {
			return e
		}
		var result engine.CallbackResult
		if c.Err() != nil || linkRevoked(dir, v) {
			return json.NewEncoder(conn).Encode(engine.CallbackResult{ID: req.ID, Status: 403})
		}
		// Only the pinned end-to-end controller can send this request. Persist
		// the revoked binding before acknowledging; ordinary relay acknowledgments
		// alone are not proof that the target has processed a revocation.
		if req.Method == "REVOKE" && req.Path == "/link" {
			if e := persistLinkRevocation(dir, v); e != nil {
				return e
			}
			e := json.NewEncoder(conn).Encode(engine.CallbackResult{ID: req.ID, Status: 200})
			if hooks != nil {
				hooks.stop()
			}
			cancel()
			return e
		}
		if hooks != nil {
			hooks.touch()
		}
		if hooks != nil && req.Method == "ASSIST" && req.Path == "/stop" {
			_ = json.NewEncoder(conn).Encode(engine.CallbackResult{ID: req.ID, Status: 200})
			hooks.stop()
			return nil
		}
		if hooks != nil && req.Method == "ASSIST" && req.Path == "/alive" && v.RelayNextSeed == "" {
			return json.NewEncoder(conn).Encode(engine.CallbackResult{ID: req.ID, Status: 200})
		}
		if req.Method == "CLAIM" && req.Path == "/claim" {
			pub := key.PubHex
			if v.RelayNextSeed != "" {
				seed, e := hex.DecodeString(v.RelayNextSeed)
				if e != nil {
					return e
				}
				next, e := relay.FabricKeyFromSeed(seed)
				if e != nil {
					return e
				}
				pub = next.PubHex
			}
			raw, _ := json.Marshal(struct {
				engine.AssistancePolicy
				Code, Secret, Name, Role, PublicKey string
			}{v.AssistancePolicy, v.RelayCode, v.Secret, v.Name, v.Role, pub})
			result = engine.CallbackResult{ID: req.ID, Status: 200, Body: raw}
		} else if req.Method == "ACTIVATE" && req.Path == "/activate" && v.RelayNextSeed != "" {
			t, e := relay.ParseAndVerifyJoinTicket(string(req.Body), true)
			if e != nil {
				return e
			}
			seed, e := hex.DecodeString(v.RelayNextSeed)
			if e != nil {
				return e
			}
			next, e := relay.FabricKeyFromSeed(seed)
			if e != nil {
				return e
			}
			mode := "owned"
			if v.Temporary() {
				mode = "assist"
				if t.TTLSec != v.DurationSec {
					return engine.ErrDenied
				}
			}
			if t.EndpointPub != next.PubHex || t.CtrlPub != currentTicket.CtrlPub || t.Gateway != currentTicket.Gateway || t.Mode != mode {
				return engine.ErrDenied
			}
			file, e := linkPath(dir, v.Name)
			if e != nil {
				return e
			}
			now, e := readDeviceLink(file)
			if e != nil || now != v {
				return engine.ErrDenied
			}
			raw, e := json.Marshal(relayBundle{Ticket: string(req.Body), Seed: v.RelayNextSeed})
			if e != nil {
				return e
			}
			now.Hub = relayBundlePrefix + base64.RawURLEncoding.EncodeToString(raw)
			now.RelayNextSeed = ""
			if e = writeDeviceLink(file, now); e != nil {
				return e
			}
			result = engine.CallbackResult{ID: req.ID, Status: 200}
		} else if v.RelayNextSeed != "" {
			result = engine.CallbackResult{ID: req.ID, Status: 403}
		} else {
			result = executeLinkRequest(c, local, base, admin, v.Role, req)
		}
		return json.NewEncoder(conn).Encode(result)
	}, nil)
}

// The pending one-time invite is claimed only after verifying both TLS pins.
func RunRelayEnrollment(ctx context.Context, store *engine.Store) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		pending, _ := store.PendingRelayDevices()
		for _, v := range pending {
			if ctx.Err() != nil {
				return
			}
			if v.NextPin != "" {
				durable := v
				durable.EndpointID = v.NextID
				durable.EndpointPin = v.NextPin
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				res, e := durable.Exchange(c, engine.CallbackRequest{ID: "claim", Method: "CLAIM", Path: "/claim"})
				cancel()
				var proof struct {
					engine.AssistancePolicy
					Code, Secret, Name, Role, PublicKey string
				}
				if e == nil && res.Status == 200 && json.Unmarshal(res.Body, &proof) == nil && proof.Name == v.Name && proof.Role == v.Role && "pk_"+proof.PublicKey == v.NextPin {
					_ = store.ClaimRelayDevicePolicy(v, proof.Code, proof.Secret, proof.AssistancePolicy)
					continue
				}
				c, cancel = context.WithTimeout(ctx, 3*time.Second)
				_, _ = v.Exchange(c, engine.CallbackRequest{ID: "activate", Method: "ACTIVATE", Path: "/activate", Body: []byte(v.ActivationTicket)})
				cancel()
				continue
			}
			c, cancel := context.WithTimeout(ctx, 3*time.Second)
			res, e := v.Exchange(c, engine.CallbackRequest{ID: "claim", Method: "CLAIM", Path: "/claim"})
			cancel()
			if e != nil || res.Status != 200 {
				continue
			}
			var proof struct {
				engine.AssistancePolicy
				Code, Secret, Name, Role, PublicKey string
			}
			if json.Unmarshal(res.Body, &proof) != nil || proof.Name != v.Name || proof.Role != v.Role {
				continue
			}
			if e := store.CheckInvitationPolicy(v.Name, proof.Code, v.Role, proof.AssistancePolicy); e != nil {
				continue
			}
			pub, e := hex.DecodeString(proof.PublicKey)
			if e != nil || len(pub) != 32 || "pk_"+proof.PublicKey == v.EndpointPin {
				continue
			}
			nextID, e := relay.NodeIDFromPublicKey(pub)
			if e != nil {
				continue
			}
			key, e := v.Key()
			if e != nil {
				continue
			}
			mode := "owned"
			ttl := time.Duration(0)
			valid := 10 * time.Minute
			policy, _ := proof.AssistancePolicy.Normalize(v.Role)
			if policy.Temporary() {
				mode = "assist"
				ttl = time.Duration(policy.DurationSec) * time.Second
				valid = ttl
			}
			ticket, _, e := relay.SignJoinTicket(key, v.Address, "", mode, proof.PublicKey, ttl, valid)
			if e != nil {
				continue
			}
			_ = store.PrepareRelayActivation(v, proof.Code, proof.Secret, nextID, "pk_"+proof.PublicKey, ticket)
		}

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
func (s Server) registerRelaySettings(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/device-relay", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		addr := s.relayAddress()
		if addr == "" {
			write(w, 200, engine.RelayStatus{State: "unknown"})
			return
		}
		status, _ := s.observeRelay(r.Context(), addr)
		write(w, 200, status)
	}))
	mux.HandleFunc("PUT /api/v1/device-relay", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		var v struct{ Address string }
		if e := decode(w, r, &v); e != nil {
			fail(w, e)
			return
		}
		if !relayDeployMu.TryLock() {
			fail(w, errors.New("中继部署进行中"))
			return
		}
		defer relayDeployMu.Unlock()
		addr, e := s.saveRelayAddress(r.Context(), v.Address)
		respond(w, map[string]any{"address": addr, "online": e == nil && addr != ""}, e)
	}))
	s.registerRelayDeploy(mux)
}
func (s Server) saveRelayAddress(ctx context.Context, raw string) (string, error) {
	file := filepath.Join(s.Store.Dir, "device-relay")
	if strings.TrimSpace(raw) == "" {
		e := os.Remove(file)
		if errors.Is(e, os.ErrNotExist) {
			e = nil
		}
		return "", e
	}
	addr, e := relay.ValidateAddress(raw)
	if e != nil {
		return "", e
	}
	status, e := probeRelay(ctx, addr)
	if e != nil {
		return "", e
	}
	saved, e := s.persistRelayAddress(addr)
	if e == nil {
		s.Store.RelayStatus.Remember(status)
	}
	return saved, e
}
func (s Server) persistRelayAddress(addr string) (string, error) {
	file := filepath.Join(s.Store.Dir, "device-relay")
	f, e := os.CreateTemp(s.Store.Dir, ".relay-")
	if e != nil {
		return "", e
	}
	defer os.Remove(f.Name())
	_, e = f.WriteString(addr + "\n")
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e == nil {
		e = os.Rename(f.Name(), file)
	}
	return addr, e
}

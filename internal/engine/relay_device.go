package engine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"magterm/internal/relay"
	"net/http"
	"time"
)

// A dedicated controller identity per link bounds the effect of a stolen
// invitation; neither the relay nor the endpoint gets the controller seed.
type RelayDevice struct {
	Name, Role, Address, ControllerSeed, EndpointID, EndpointPin, Binding string
	Expires                                                               int64
	NextID, NextPin, ActivationTicket, PendingBinding                     string
}

const relayDeviceCols = "name,role,address,controller_seed,endpoint_id,endpoint_pin,binding,expires,next_id,next_pin,activation_ticket,pending_binding"

func scanRelayDevice(row interface{ Scan(...any) error }) (RelayDevice, error) {
	var v RelayDevice
	e := row.Scan(&v.Name, &v.Role, &v.Address, &v.ControllerSeed, &v.EndpointID, &v.EndpointPin, &v.Binding, &v.Expires, &v.NextID, &v.NextPin, &v.ActivationTicket, &v.PendingBinding)
	if errors.Is(e, sql.ErrNoRows) {
		e = ErrNotFound
	}
	return v, e
}
func (s *Store) RelayDevice(name string) (RelayDevice, error) {
	return scanRelayDevice(s.DB.QueryRow("SELECT "+relayDeviceCols+" FROM relay_devices WHERE name=?", name))
}
func (s *Store) SaveRelayDevice(v RelayDevice, code string) error {
	res, e := s.DB.Exec("INSERT INTO relay_devices("+relayDeviceCols+") SELECT ?,?,?,?,?,?,?,?,?,?,?,? WHERE EXISTS(SELECT 1 FROM device_invites WHERE name=? AND digest=? AND expires>?) ON CONFLICT(name) DO UPDATE SET role=excluded.role,address=excluded.address,controller_seed=excluded.controller_seed,endpoint_id=excluded.endpoint_id,endpoint_pin=excluded.endpoint_pin,binding='',expires=excluded.expires,next_id='',next_pin='',activation_ticket='',pending_binding='' WHERE relay_devices.binding=''", v.Name, v.Role, v.Address, v.ControllerSeed, v.EndpointID, v.EndpointPin, "", v.Expires, "", "", "", "", v.Name, digest(code), time.Now().UnixMilli())
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return ErrDenied
	}
	return nil
}
func (s *Store) PendingRelayDevices() ([]RelayDevice, error) {
	rows, e := s.DB.Query("SELECT "+relayDeviceCols+" FROM relay_devices WHERE binding='' AND expires>?", time.Now().UnixMilli())
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []RelayDevice
	for rows.Next() {
		v, e := scanRelayDevice(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// The invitation key is only for provisioning. Bind the device-generated key
// before sending a durable ticket. A replay cannot change the selected key.
func (s *Store) PrepareRelayActivation(v RelayDevice, code, secret, nextID, nextPin, ticket string) error {
	if len(code) != 48 || len(secret) != 64 || nextID == "" || nextPin == "" || ticket == "" {
		return ErrDenied
	}
	res, e := s.DB.Exec("UPDATE relay_devices SET next_id=?,next_pin=?,activation_ticket=?,pending_binding=? WHERE name=? AND controller_seed=? AND endpoint_pin=? AND binding='' AND next_pin='' AND EXISTS(SELECT 1 FROM device_invites WHERE name=? AND digest=? AND expires>?)", nextID, nextPin, ticket, digest(secret), v.Name, v.ControllerSeed, v.EndpointPin, v.Name, digest(code), time.Now().UnixMilli())
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return ErrDenied
	}
	return nil
}

// Atomic claim: only this exact pending relay identity and the existing invite
// can create a node. The stored key binding is part of the same transaction.
func (s *Store) ClaimRelayDevice(v RelayDevice, code, secret string) error {
	return s.ClaimRelayDevicePolicy(v, code, secret, AssistancePolicy{})
}
func (s *Store) ClaimRelayDevicePolicy(v RelayDevice, code, secret string, policy AssistancePolicy) error {
	if len(code) != 48 || len(secret) != 64 || v.NextPin == "" || v.NextID == "" {
		return ErrDenied
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var label, role string
	e = tx.QueryRow("SELECT label,role FROM device_invites WHERE name=? AND digest=? AND expires>? AND EXISTS(SELECT 1 FROM relay_devices WHERE name=? AND endpoint_pin=? AND controller_seed=? AND binding='' AND next_pin=? AND pending_binding=?)", v.Name, digest(code), time.Now().UnixMilli(), v.Name, v.EndpointPin, v.ControllerSeed, v.NextPin, digest(secret)).Scan(&label, &role)
	if errors.Is(e, sql.ErrNoRows) {
		return ErrDenied
	}
	if e != nil {
		return e
	}
	saved, e := scanAssistancePolicy(tx, v.Name, code)
	policy, pe := policy.Normalize(v.Role)
	if e != nil || pe != nil || saved != policy || role != v.Role {
		return ErrDenied
	}
	if _, e = tx.Exec("INSERT INTO nodes(name,label,mode,url,created) VALUES(?,?,?,?,?)", v.Name, label, "callback_"+role, "callback://"+v.Name, time.Now().UnixMilli()); e != nil {
		return e
	}
	binding := digest(secret)
	if _, e = tx.Exec("INSERT INTO callback_peers(name,role,digest,lifetime,assist_until,last_seen,duration_sec) VALUES(?,?,?,?,?,?,?)", v.Name, role, binding, policy.Lifetime, policy.Deadline(time.Now()), time.Now().UnixMilli(), policy.DurationSec); e != nil {
		return e
	}
	if _, e = tx.Exec("UPDATE relay_devices SET binding=?,endpoint_id=next_id,endpoint_pin=next_pin,next_id='',next_pin='',activation_ticket='',pending_binding='' WHERE name=?", binding, v.Name); e != nil {
		return e
	}
	if _, e = tx.Exec("DELETE FROM device_invites WHERE name=?", v.Name); e != nil {
		return e
	}
	return tx.Commit()
}
func (v RelayDevice) Key() (relay.FabricKey, error) {
	b, e := hex.DecodeString(v.ControllerSeed)
	if e != nil {
		return relay.FabricKey{}, e
	}
	return relay.FabricKeyFromSeed(b)
}
func (v RelayDevice) Exchange(ctx context.Context, req CallbackRequest) (CallbackResult, error) {
	key, e := v.Key()
	if e != nil {
		return CallbackResult{}, e
	}
	c, _, e := relay.DialAgentE2EE(ctx, v.Address, key, v.EndpointID, v.EndpointPin)
	if e != nil {
		return CallbackResult{}, e
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(35 * time.Second)
	}
	_ = c.SetDeadline(deadline)
	if e = json.NewEncoder(c).Encode(req); e != nil {
		return CallbackResult{}, e
	}
	var out CallbackResult
	e = json.NewDecoder(io.LimitReader(c, 12<<20)).Decode(&out)
	if e != nil {
		return out, errors.New("回连执行结果未知；不自动重放")
	}
	if out.ID != req.ID || out.Status < 200 || out.Status > 599 || len(out.Body) > CallbackBodyLimit {
		return out, errors.New("无效加密回连结果")
	}
	return out, nil
}

type relayTransport struct {
	store          *Store
	name, identity string
}

func (t relayTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	v, e := t.store.RelayDevice(t.name)
	if e != nil || v.Binding == "" {
		return nil, ErrDenied
	}
	var binding string
	if e = t.store.DB.QueryRow("SELECT digest FROM callback_peers WHERE name=? AND EXISTS(SELECT 1 FROM node_identity WHERE name=? AND id=?) AND (assist_until=0 OR (assist_until>? AND last_seen>?))", t.name, t.name, t.identity, time.Now().UnixMilli(), time.Now().Add(-AssistanceSilence).UnixMilli()).Scan(&binding); e != nil || binding != v.Binding {
		return nil, ErrDenied
	}
	var body []byte
	if r.Body != nil {
		defer r.Body.Close()
		body, e = io.ReadAll(io.LimitReader(r.Body, CallbackBodyLimit+1))
		if e != nil {
			return nil, e
		}
		if len(body) > CallbackBodyLimit {
			return nil, ErrCapacity
		}
	}
	id, e := Random(16)
	if e != nil {
		return nil, e
	}
	out, e := v.Exchange(r.Context(), CallbackRequest{ID: id, Method: r.Method, Path: r.URL.RequestURI(), Body: body})
	if e != nil {
		return nil, e
	}
	return &http.Response{StatusCode: out.Status, Status: fmt.Sprintf("%d %s", out.Status, http.StatusText(out.Status)), Body: io.NopCloser(bytes.NewReader(out.Body)), Header: http.Header{"Content-Type": []string{"application/json"}}, Request: r}, nil
}

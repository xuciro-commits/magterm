package engine

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// An invitation expires independently of the connection it authorizes.
// Empty lifetime is the historical persistent invitation.
type AssistancePolicy struct {
	Lifetime    string `json:"lifetime,omitempty"`
	DurationSec int64  `json:"duration_sec,omitempty"`
}

const OnceDurationSec = 8 * 60 * 60
const AssistanceSilence = 90 * time.Second

func (p AssistancePolicy) Temporary() bool { return p.Lifetime == "once" || p.Lifetime == "timed" }
func (p AssistancePolicy) Normalize(role string) (AssistancePolicy, error) {
	switch p.Lifetime {
	case "", "persistent":
		if p.DurationSec != 0 {
			return p, errors.New("长期连接不能设置限时")
		}
		return AssistancePolicy{Lifetime: "persistent"}, nil
	case "once":
		if p.DurationSec != 0 && p.DurationSec != OnceDurationSec {
			return p, errors.New("单次协助期限无效")
		}
		p.DurationSec = OnceDurationSec
	case "timed":
		if p.DurationSec < 60 || p.DurationSec > 24*60*60 {
			return p, errors.New("限时协助支持 1 分钟至 24 小时")
		}
	default:
		return p, errors.New("无效连接有效期")
	}
	if role != "terminal" {
		return p, errors.New("临时协助仅支持终端；执行网关需长期连接")
	}
	return p, nil
}

func (p AssistancePolicy) Deadline(now time.Time) int64 {
	if !p.Temporary() {
		return 0
	}
	return now.Add(time.Duration(p.DurationSec) * time.Second).UnixMilli()
}

func scanAssistancePolicy(tx *sql.Tx, name, code string) (AssistancePolicy, error) {
	var p AssistancePolicy
	e := tx.QueryRow("SELECT lifetime,duration_sec FROM device_invites WHERE name=? AND digest=? AND expires>?", name, digest(code), time.Now().UnixMilli()).Scan(&p.Lifetime, &p.DurationSec)
	if errors.Is(e, sql.ErrNoRows) {
		e = ErrDenied
	}
	return p, e
}

// Conditional identity prevents stale stop/heartbeat from deleting a renewed
// invitation or a later device with the same name.
func (s *Store) EndAssistance(name, identity string) error {
	r, e := s.DB.Exec("DELETE FROM nodes WHERE name=? AND EXISTS(SELECT 1 FROM callback_peers c JOIN node_identity ni ON ni.name=c.name WHERE c.name=? AND ni.id=? AND c.assist_until>0)", name, name, identity)
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return ErrDenied
	}
	s.Callbacks.Revoke(identity)
	s.FleetStatus.Forget(name)
	return nil
}

func (s *Store) TouchAssistance(name, binding string) {
	_, _ = s.DB.Exec("UPDATE callback_peers SET last_seen=? WHERE name=? AND digest=? AND assist_until>? AND last_seen>?", time.Now().UnixMilli(), name, binding, time.Now().UnixMilli(), time.Now().Add(-AssistanceSilence).UnixMilli())
}

func (s *Store) TouchCallbackAssistance(name, identity string) {
	_, _ = s.DB.Exec("UPDATE callback_peers SET last_seen=? WHERE name=? AND EXISTS(SELECT 1 FROM node_identity WHERE name=? AND id=?) AND assist_until>? AND last_seen>?", time.Now().UnixMilli(), name, name, identity, time.Now().UnixMilli(), time.Now().Add(-AssistanceSilence).UnixMilli())
}

type AssistancePeer struct {
	Name, Binding, Identity string
	Until                   int64
}

func (s *Store) RelayAssistancePeers() ([]AssistancePeer, error) {
	rows, e := s.DB.Query("SELECT c.name,c.digest,c.assist_until FROM callback_peers c JOIN relay_devices r ON r.name=c.name AND r.binding=c.digest WHERE c.assist_until>? AND c.last_seen>?", time.Now().UnixMilli(), time.Now().Add(-AssistanceSilence).UnixMilli())
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []AssistancePeer
	for rows.Next() {
		var v AssistancePeer
		if e = rows.Scan(&v.Name, &v.Binding, &v.Until); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) SweepAssistance(now int64) error {
	// Revocation is enforced on every route independently of this cleanup.
	rows, e := s.DB.Query("SELECT c.name,c.digest,ni.id FROM callback_peers c JOIN node_identity ni ON ni.name=c.name WHERE c.assist_until>0 AND (c.assist_until<=? OR c.last_seen<=?)", now, now-AssistanceSilence.Milliseconds())
	if e != nil {
		return e
	}
	var peers []AssistancePeer
	for rows.Next() {
		var p AssistancePeer
		if e = rows.Scan(&p.Name, &p.Binding, &p.Identity); e != nil {
			rows.Close()
			return e
		}
		peers = append(peers, p)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, p := range peers {
		// Recheck silence under the deletion statement; a fresh heartbeat wins.
		r, e := s.DB.Exec("DELETE FROM nodes WHERE name=? AND EXISTS(SELECT 1 FROM callback_peers c JOIN node_identity ni ON ni.name=c.name WHERE c.name=? AND c.digest=? AND ni.id=? AND c.assist_until>0 AND (c.assist_until<=? OR c.last_seen<=?))", p.Name, p.Name, p.Binding, p.Identity, now, now-AssistanceSilence.Milliseconds())
		if e != nil {
			return e
		}
		if n, _ := r.RowsAffected(); n > 0 {
			s.Callbacks.Revoke(p.Identity)
			s.FleetStatus.Forget(p.Name)
		}
	}
	return nil
}

// Stop is best-effort notification after authoritative revocation. A relay
// endpoint also has a local watchdog and deadline, even if this packet is lost.
func (s *Store) NotifyAssistanceStop(v RelayDevice) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = v.Exchange(ctx, CallbackRequest{ID: "assist-stop", Method: "ASSIST", Path: "/stop"})
}

func (s *Store) CheckInvitationPolicy(name, code, role string, p AssistancePolicy) error {
	p, e := p.Normalize(role)
	if e != nil {
		return ErrDenied
	}
	var actual AssistancePolicy
	e = s.DB.QueryRow("SELECT lifetime,duration_sec FROM device_invites WHERE name=? AND digest=? AND role=? AND expires>?", name, digest(code), role, time.Now().UnixMilli()).Scan(&actual.Lifetime, &actual.DurationSec)
	if e != nil || actual != p {
		return ErrDenied
	}
	return nil
}

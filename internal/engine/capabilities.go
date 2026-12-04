package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Persistent, explicit discovery bindings. They are not OS sandbox grants.
type CapabilityBinding struct {
	ID        string `json:"id"`
	Node      string `json:"node"`
	Enabled   bool   `json:"enabled"`
	State     string `json:"state"`
	Version   string `json:"version,omitempty"`
	CheckedAt int64  `json:"checked_at,omitempty"`
}

func (s *Store) CapabilityBindings() ([]CapabilityBinding, error) {
	rows, e := s.DB.Query("SELECT capability,node,enabled,state,version,checked_at FROM capability_bindings ORDER BY node,capability")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []CapabilityBinding{}
	for rows.Next() {
		var v CapabilityBinding
		if e = rows.Scan(&v.ID, &v.Node, &v.Enabled, &v.State, &v.Version, &v.CheckedAt); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) SetCapabilityBinding(p Principal, id, node string, enabled bool) error {
	if !p.Admin {
		return ErrDenied
	}
	if !validName.MatchString(id) || !validName.MatchString(node) {
		return ErrDenied
	}
	if node != "local" {
		if _, e := s.Node(node); e != nil {
			return e
		}
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	_, e = tx.Exec("INSERT INTO capability_bindings(capability,node,enabled,state,version,checked_at) VALUES(?,?,?,'unknown','',0) ON CONFLICT(capability,node) DO UPDATE SET enabled=excluded.enabled", id, node, enabled)
	if e != nil {
		return e
	}
	if !enabled {
		if _, e = tx.Exec("DELETE FROM capability_grants WHERE capability=? AND node=?", id, node); e != nil {
			return e
		}
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "capability.binding", node+"/"+id); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	if !enabled {
		s.CancelMCPJobsFor("", id)
	}
	return nil
}
func (s *Store) UpdateCapabilityProbe(p Principal, id, node, state, version string) error {
	if !p.Admin {
		return ErrDenied
	}
	r, e := s.DB.Exec("UPDATE capability_bindings SET state=?,version=?,checked_at=? WHERE capability=? AND node=?", state, version, time.Now().UnixMilli(), id, node)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
func (s *Store) CapabilityGrant(actor, id, node string) bool {
	var yes bool
	_ = s.DB.QueryRow("SELECT enabled FROM capability_grants WHERE actor=? AND capability=? AND node=?", actor, id, node).Scan(&yes)
	return yes
}
func (s *Store) SetCapabilityGrant(p Principal, actor, id, node string, enabled bool) error {
	if !p.Admin {
		return ErrDenied
	}
	if enabled {
		clients, e := s.Clients(p)
		if e != nil {
			return e
		}
		eligible := false
		for _, c := range clients {
			if c.Name == actor && !c.Revoked {
				principal := Principal{Name: c.Name, Workspace: c.Workspace, Grants: c.Grants}
				_, err := s.Workspace(principal, c.Workspace)
				eligible = principal.AllowsNode(node) && err == nil
			}
		}
		if !eligible {
			return ErrDenied
		}
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var allowed bool
	e = tx.QueryRow("SELECT b.enabled FROM capability_bindings b JOIN clients c ON c.name=? AND c.revoked=0 WHERE b.capability=? AND b.node=?", actor, id, node).Scan(&allowed)
	if errors.Is(e, sql.ErrNoRows) || !allowed {
		return ErrDenied
	}
	if e != nil {
		return e
	}
	_, e = tx.Exec("INSERT INTO capability_grants(actor,capability,node,enabled) VALUES(?,?,?,?) ON CONFLICT(actor,capability,node) DO UPDATE SET enabled=excluded.enabled", actor, id, node, enabled)
	if e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "capability.grant", actor+"/"+node+"/"+id); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	if !enabled {
		s.CancelMCPJobsFor(actor, id)
	}
	return nil
}

type CompatibilityReport struct {
	Actor   string `json:"actor"`
	Kind    string `json:"kind"`
	State   string `json:"state"`
	Note    string `json:"note"`
	At      int64  `json:"at"`
	Version string `json:"version"`
}

func (s *Store) CompatibilityReports(p Principal) ([]CompatibilityReport, error) {
	if !p.Admin {
		return nil, ErrDenied
	}
	rows, e := s.DB.Query("SELECT actor,kind,state,note,at,version FROM compatibility_reports ORDER BY actor,kind")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []CompatibilityReport{}
	for rows.Next() {
		var v CompatibilityReport
		if e = rows.Scan(&v.Actor, &v.Kind, &v.State, &v.Note, &v.At, &v.Version); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) SetCompatibilityReport(p Principal, v CompatibilityReport) error {
	if !p.Admin {
		return ErrDenied
	}
	switch v.Kind {
	case "image", "audio", "resource", "resource_link", "json", "schema", "computer_use":
	default:
		return ErrDenied
	}
	switch v.State {
	case "verified", "unsupported", "unknown":
	default:
		return ErrDenied
	}
	if len(v.Note) > 1024 {
		return ErrDenied
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	r, e := tx.Exec("INSERT INTO compatibility_reports(actor,kind,state,note,at,version) SELECT name,?,?,?,?,? FROM clients WHERE name=? AND revoked=0 ON CONFLICT(actor,kind) DO UPDATE SET state=excluded.state,note=excluded.note,at=excluded.at,version=excluded.version", v.Kind, v.State, v.Note, time.Now().UnixMilli(), Version, v.Actor)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "compatibility.report", v.Actor+"/"+v.Kind+"/"+v.State); e != nil {
		return e
	}
	return tx.Commit()
}

// CurrentPrincipal refreshes authenticated client grants; owner-authenticated
// delegated principals carry the already narrowed transport scope.
func (s *Store) CurrentPrincipal(p Principal) (Principal, error) {
	return s.CurrentPrincipalContext(context.Background(), p)
}

func (s *Store) CurrentPrincipalContext(ctx context.Context, p Principal) (Principal, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if p.Admin {
		return p, nil
	}
	var fresh Principal
	fresh.Name = p.Name
	var nodes string
	e := s.DB.QueryRowContext(ctx, `SELECT c.workspace,COALESCE(g.allow_pty,1),COALESCE(g.allowed_nodes,'["local"]'),COALESCE(g.allow_remote_ingress,0),COALESCE(g.disallow_collab,0)
 FROM clients c LEFT JOIN client_grants g ON g.name=c.name WHERE c.name=? AND c.revoked=0`, p.Name).Scan(&fresh.Workspace, &fresh.Grants.AllowPTY, &nodes, &fresh.Grants.AllowRemoteIngress, &fresh.Grants.DisallowCollab)
	if errors.Is(e, sql.ErrNoRows) {
		return Principal{}, ErrDenied
	}
	if e != nil {
		return Principal{}, e
	}
	if e = json.Unmarshal([]byte(nodes), &fresh.Grants.AllowedNodes); e != nil {
		return Principal{}, e
	}
	fresh.Grants = normalizeGrants(fresh.Grants)
	return fresh, nil
}

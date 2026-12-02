package engine

import (
	"database/sql"
	"errors"
	"time"
)

// Credentials are never included in the public MCP resource DTO. They reside
// in the same private local database as the existing bearer credentials.
type MCPOAuth struct {
	RequireIssuer                                                           bool
	ID                                                                      string
	Revision                                                                int64
	Issuer, AuthorizationURL, TokenURL, ClientID, Scope, Resource, Redirect string
	StateHash, Verifier                                                     string
	Deadline                                                                int64
	Access, Refresh                                                         string
	Expires                                                                 int64
	Generation                                                              int64
}

func (s *Store) MCPOAuth(id string) (MCPOAuth, error) {
	var v MCPOAuth
	e := s.DB.QueryRow("SELECT id,revision,issuer,authorization_url,token_url,client_id,scope,resource,redirect,state_hash,verifier,deadline,access,refresh,expires,generation,require_issuer FROM mcp_oauth WHERE id=?", id).Scan(&v.ID, &v.Revision, &v.Issuer, &v.AuthorizationURL, &v.TokenURL, &v.ClientID, &v.Scope, &v.Resource, &v.Redirect, &v.StateHash, &v.Verifier, &v.Deadline, &v.Access, &v.Refresh, &v.Expires, &v.Generation, &v.RequireIssuer)
	if errors.Is(e, sql.ErrNoRows) {
		e = ErrNotFound
	}
	return v, e
}
func (s *Store) MCPOAuthByState(hash string) (MCPOAuth, error) {
	var id string
	e := s.DB.QueryRow("SELECT id FROM mcp_oauth WHERE state_hash=? AND deadline>?", hash, time.Now().Unix()).Scan(&id)
	if errors.Is(e, sql.ErrNoRows) {
		return MCPOAuth{}, ErrNotFound
	}
	if e != nil {
		return MCPOAuth{}, e
	}
	v, e := s.MCPOAuth(id)
	if e != nil || v.StateHash != hash {
		return MCPOAuth{}, ErrDenied
	}
	return v, nil
}
func (s *Store) ConfigureMCPOAuth(p Principal, v MCPOAuth) error {
	if !p.Admin {
		return ErrDenied
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	r, e := tx.Exec("UPDATE mcp_servers SET revision=revision+1,bearer='' WHERE id=? AND revision=? AND transport='http' AND endpoint=? AND EXISTS(SELECT 1 FROM capability_bindings b WHERE b.capability=mcp_servers.id AND b.node=mcp_servers.node AND b.enabled=0)", v.ID, v.Revision, v.Resource)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return errors.New("先停用资源并刷新配置")
	}
	if e = resetMCPConfiguration(tx, v.ID); e != nil {
		return e
	}
	if _, e = tx.Exec("DELETE FROM mcp_oauth WHERE id=?", v.ID); e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO mcp_oauth(id,revision,issuer,authorization_url,token_url,client_id,scope,resource,redirect,state_hash,verifier,deadline,require_issuer) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)", v.ID, v.Revision+1, v.Issuer, v.AuthorizationURL, v.TokenURL, v.ClientID, v.Scope, v.Resource, v.Redirect, v.StateHash, v.Verifier, v.Deadline, v.RequireIssuer); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	s.CancelMCPJobsFor("", v.ID)
	return nil
}
func (s *Store) ConsumeMCPOAuth(v MCPOAuth) error {
	r, e := s.DB.Exec("UPDATE mcp_oauth SET state_hash='',verifier='',deadline=0 WHERE id=? AND revision=? AND state_hash=? AND deadline>? AND state_hash<>''", v.ID, v.Revision, v.StateHash, time.Now().Unix())
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return ErrDenied
	}
	return nil
}
func (s *Store) SaveMCPOAuthTokens(v MCPOAuth, access, refresh string, expires int64) error {
	r, e := s.DB.Exec("UPDATE mcp_oauth SET access=?,refresh=?,expires=?,generation=generation+1 WHERE id=? AND revision=? AND generation=? AND state_hash='' AND EXISTS(SELECT 1 FROM mcp_servers m WHERE m.id=mcp_oauth.id AND m.revision=mcp_oauth.revision)", access, refresh, expires, v.ID, v.Revision, v.Generation)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return ErrDenied
	}
	return nil
}

// Invalidate only the exact token generation that received a rejection.
func (s *Store) InvalidateMCPOAuth(v MCPOAuth) error {
	_, e := s.DB.Exec("UPDATE mcp_oauth SET expires=0 WHERE id=? AND revision=? AND generation=?", v.ID, v.Revision, v.Generation)
	return e
}
func (s *Store) DisconnectMCPOAuth(p Principal, id string, revision int64) error {
	if !p.Admin {
		return ErrDenied
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	r, e := tx.Exec("UPDATE mcp_servers SET revision=revision+1 WHERE id=? AND revision=? AND EXISTS(SELECT 1 FROM mcp_oauth o WHERE o.id=mcp_servers.id)", id, revision)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return ErrDenied
	}
	if _, e = tx.Exec("DELETE FROM mcp_oauth WHERE id=?", id); e != nil {
		return e
	}
	if e = resetMCPConfiguration(tx, id); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	s.CancelMCPJobsFor("", id)
	return nil
}

func (v MCPOAuth) Status(now int64) string {
	if v.StateHash != "" && v.Deadline > now {
		return "pending"
	}
	if v.Access != "" && v.Expires > now {
		return "authorized"
	}
	if v.Refresh != "" {
		return "refreshable"
	}
	return "reauthorize"
}

// ConsumeIngressOAuthCode atomically records a verified authorization code's
// nonce until its signed expiry. No bearer or refresh credentials are stored.
func (s *Store) ConsumeIngressOAuthCode(nonce string, expires, now int64) (bool, error) {
	if nonce == "" || expires < now {
		return false, nil
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return false, e
	}
	defer tx.Rollback()
	if _, e = tx.Exec("DELETE FROM mcp_oauth_consumed WHERE expires<?", now); e != nil {
		return false, e
	}
	r, e := tx.Exec("INSERT OR IGNORE INTO mcp_oauth_consumed(nonce_hash,expires) VALUES(?,?)", digest(nonce), expires)
	if e != nil {
		return false, e
	}
	n, e := r.RowsAffected()
	if e != nil {
		return false, e
	}
	if e = tx.Commit(); e != nil {
		return false, e
	}
	return n == 1, nil
}

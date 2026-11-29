package engine

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

func (s *Store) EditClient(p Principal, name, label, workspace string) error {
	return s.EditClientWithGrants(p, name, label, workspace, nil)
}

func (s *Store) EditClientWithGrants(p Principal, name, label, workspace string, grants *ClientGrants) error {
	if !p.Admin {
		return ErrDenied
	}
	label = strings.TrimSpace(label)
	if label == "" || utf8.RuneCountInString(label) > 100 {
		return errors.New("显示名称须为 1–100 个字符")
	}
	if _, e := s.Workspace(p, workspace); e != nil {
		return e
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var old string
	if e = tx.QueryRow("SELECT workspace FROM clients WHERE name=? AND revoked=0", name).Scan(&old); e != nil {
		return ErrNotFound
	}
	if _, e = tx.Exec("UPDATE clients SET workspace=? WHERE name=?", workspace, name); e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO client_metadata(name,label,deleted) VALUES(?,?,0) ON CONFLICT(name) DO UPDATE SET label=excluded.label", name, label); e != nil {
		return e
	}
	if grants != nil {
		if e = saveGrantsTx(tx, name, *grants); e != nil {
			return e
		}
	}
	if old != workspace {
		if _, e = tx.Exec("UPDATE jobs SET cancel_requested=1 WHERE actor=? AND state IN ('starting','running')", name); e != nil {
			return e
		}
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "client.edit", name); e != nil {
		return e
	}
	return tx.Commit()
}

func (s *Store) ArchiveClient(p Principal, name string) error {
	if !p.Admin {
		return ErrDenied
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var revoked bool
	if e = tx.QueryRow("SELECT revoked FROM clients WHERE name=?", name).Scan(&revoked); e != nil {
		return ErrNotFound
	}
	if !revoked {
		return ErrDenied
	}
	for _, table := range []string{"tunnels", "local_clients", "client_grants"} {
		if _, e = tx.Exec("DELETE FROM "+table+" WHERE name=?", name); e != nil {
			return e
		}
	}
	if _, e = tx.Exec("INSERT INTO client_metadata(name,label,deleted) VALUES(?,?,1) ON CONFLICT(name) DO UPDATE SET deleted=1", name, name); e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "client.delete", name); e != nil {
		return e
	}
	return tx.Commit()
}

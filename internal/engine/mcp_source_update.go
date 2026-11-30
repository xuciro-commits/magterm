package engine

import (
	"encoding/json"
	"errors"
	"time"
)

// Source updates replace the complete discovered configuration, not a merge
// with old local env. Bearer/OAuth must be explicitly disconnected/cleared.
func (s *Store) UpdateDiscoveredMCP(p Principal, id string, revision int64, v MCPServer, origin ResourceOrigin) error {
	if !p.Admin {
		return ErrDenied
	}
	v, e := s.validateMCPConfig(v)
	if e != nil {
		return e
	}
	key, meta, e := resourceOriginFields(&origin)
	if e != nil {
		return e
	}
	if v.Bearer != "" {
		return ErrDenied
	}
	args, _ := json.Marshal(v.Args)
	env, _ := json.Marshal(v.Env)
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	r, e := tx.Exec(`UPDATE mcp_servers SET name=?,command=?,args=?,endpoint=?,cwd=?,env=?,transport=?,source_meta=?,revision=revision+1 WHERE id=? AND revision=? AND source_key=? AND node=? AND bearer='' AND NOT EXISTS(SELECT 1 FROM mcp_oauth o WHERE o.id=mcp_servers.id) AND EXISTS(SELECT 1 FROM capability_bindings b WHERE b.capability=mcp_servers.id AND b.node=mcp_servers.node AND b.enabled=0)`, v.Name, v.Command, string(args), v.Endpoint, v.Cwd, string(env), v.Transport, meta, id, revision, key, v.Node)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return errors.New("停用资源、清除凭据并刷新配置后再更新；不能改变所属终端")
	}
	if _, e = tx.Exec("DELETE FROM capability_grants WHERE capability=?", id); e != nil {
		return e
	}
	if _, e = tx.Exec("UPDATE capability_bindings SET state='unknown',version='',checked_at=0 WHERE capability=?", id); e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "mcp.source_update", id); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	s.CancelMCPJobsFor("", id)
	return nil
}

package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"time"
)

// Historical configurations intentionally omit credential-bearing values.
// Arguments and endpoint paths may contain credentials too; they must be
// explicitly supplied again, as must every environment value.
const mcpHistoryLimit = 5

type MCPVersion struct {
	Revision          int64    `json:"revision"`
	Name              string   `json:"name"`
	Node              string   `json:"node"`
	Transport         string   `json:"transport"`
	Command           string   `json:"command,omitempty"`
	Cwd               string   `json:"cwd,omitempty"`
	EndpointOrigin    string   `json:"endpoint_origin,omitempty"`
	ArgCount          int      `json:"arg_count"`
	EnvKeys           []string `json:"env_keys"`
	HadAuthentication bool     `json:"had_authentication"`
	ArchivedAt        int64    `json:"archived_at"`
}
type MCPRollback struct {
	Revision int64             `json:"revision"`
	Target   int64             `json:"target"`
	Args     []string          `json:"args"`
	Env      map[string]string `json:"env"`
	Endpoint string            `json:"endpoint"`
}

func endpointOrigin(raw string) string {
	u, e := url.Parse(raw)
	if e != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
func archiveMCPConfig(tx *sql.Tx, id string, revision int64) error {
	var v MCPVersion
	var args, env, endpoint string
	e := tx.QueryRow(`SELECT m.revision,m.name,m.node,m.transport,m.command,m.cwd,m.endpoint,m.args,m.env,(m.bearer<>'' OR EXISTS(SELECT 1 FROM mcp_oauth o WHERE o.id=m.id)) FROM mcp_servers m WHERE m.id=? AND m.revision=?`, id, revision).Scan(&v.Revision, &v.Name, &v.Node, &v.Transport, &v.Command, &v.Cwd, &endpoint, &args, &env, &v.HadAuthentication)
	if errors.Is(e, sql.ErrNoRows) {
		return errors.New("configuration changed; refresh revision")
	}
	if e != nil {
		return e
	}
	var argv []string
	var vars map[string]string
	if e = json.Unmarshal([]byte(args), &argv); e != nil {
		return e
	}
	if e = json.Unmarshal([]byte(env), &vars); e != nil {
		return e
	}
	v.ArgCount = len(argv)
	v.EnvKeys = []string{}
	for k := range vars {
		v.EnvKeys = append(v.EnvKeys, k)
	}
	slices.Sort(v.EnvKeys)
	v.EndpointOrigin = endpointOrigin(endpoint)
	v.ArchivedAt = time.Now().UnixMilli()
	raw, e := json.Marshal(v)
	if e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO mcp_history(server_id,revision,snapshot) VALUES(?,?,?)", id, revision, raw); e != nil {
		return e
	}
	_, e = tx.Exec("DELETE FROM mcp_history WHERE server_id=? AND revision NOT IN (SELECT revision FROM mcp_history WHERE server_id=? ORDER BY revision DESC LIMIT ?)", id, id, mcpHistoryLimit)
	return e
}
func (s *Store) MCPHistory(p Principal, id string) ([]MCPVersion, error) {
	if !p.Admin {
		return nil, ErrDenied
	}
	rows, e := s.DB.Query("SELECT snapshot FROM mcp_history WHERE server_id=? ORDER BY revision DESC", id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []MCPVersion{}
	for rows.Next() {
		var raw []byte
		var v MCPVersion
		if e = rows.Scan(&raw); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(raw, &v); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Clear the source digest rather than claim a manually edited or reconstructed
// configuration still matches the original source bytes.
func markMCPSourceDiverged(tx *sql.Tx, id string) error {
	var raw string
	if e := tx.QueryRow("SELECT source_meta FROM mcp_servers WHERE id=?", id).Scan(&raw); e != nil {
		return e
	}
	origin := decodeResourceOrigin(raw)
	if origin == nil {
		return nil
	}
	origin.Digest = ""
	b, e := json.Marshal(origin)
	if e != nil {
		return e
	}
	_, e = tx.Exec("UPDATE mcp_servers SET source_meta=? WHERE id=?", string(b), id)
	return e
}
func resetMCPConfiguration(tx *sql.Tx, id string) error {
	if _, e := tx.Exec("DELETE FROM capability_grants WHERE capability=?", id); e != nil {
		return e
	}
	_, e := tx.Exec("UPDATE capability_bindings SET enabled=0,state='unknown',version='',checked_at=0 WHERE capability=?", id)
	return e
}
func (s *Store) RollbackMCP(p Principal, id string, in MCPRollback) error {
	if !p.Admin {
		return ErrDenied
	}
	if in.Target <= 0 || in.Target >= in.Revision {
		return errors.New("invalid historical revision")
	}
	// Validate filesystem/SSH config before opening write transaction.
	var raw []byte
	var old MCPVersion
	e := s.DB.QueryRow("SELECT snapshot FROM mcp_history WHERE server_id=? AND revision=?", id, in.Target).Scan(&raw)
	if errors.Is(e, sql.ErrNoRows) {
		return ErrNotFound
	}
	if e != nil {
		return e
	}
	if e = json.Unmarshal(raw, &old); e != nil {
		return e
	}
	if len(in.Args) != old.ArgCount || len(in.Env) != len(old.EnvKeys) {
		return errors.New("重新填写历史版本所需的全部参数与环境变量")
	}
	for _, k := range old.EnvKeys {
		if _, ok := in.Env[k]; !ok {
			return errors.New("历史环境变量名称不匹配")
		}
	}
	if old.Transport == "http" && (in.Endpoint == "" || endpointOrigin(in.Endpoint) != old.EndpointOrigin) {
		return errors.New("重新填写历史 HTTP 地址，必须匹配原服务 origin")
	}
	v, e := s.validateMCPConfig(MCPServer{Name: old.Name, Node: old.Node, Transport: old.Transport, Command: old.Command, Cwd: old.Cwd, Args: in.Args, Env: in.Env, Endpoint: in.Endpoint})
	if e != nil {
		return e
	}
	args, _ := json.Marshal(v.Args)
	env, _ := json.Marshal(v.Env)
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = archiveMCPConfig(tx, id, in.Revision); e != nil {
		return e
	}
	r, e := tx.Exec(`UPDATE mcp_servers SET name=?,command=?,args=?,endpoint=?,cwd=?,env=?,transport=?,bearer='',revision=revision+1 WHERE id=? AND revision=? AND node=? AND EXISTS(SELECT 1 FROM capability_bindings b WHERE b.capability=mcp_servers.id AND b.node=mcp_servers.node AND b.enabled=0) AND NOT EXISTS(SELECT 1 FROM mcp_oauth o WHERE o.id=mcp_servers.id)`, v.Name, v.Command, string(args), v.Endpoint, v.Cwd, string(env), v.Transport, id, in.Revision, v.Node)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return errors.New("停用资源、解除 OAuth 并刷新版本后再回退")
	}
	if e = markMCPSourceDiverged(tx, id); e != nil {
		return e
	}
	if e = resetMCPConfiguration(tx, id); e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "mcp.rollback", id); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	s.CancelMCPJobsFor("", id)
	return nil
}

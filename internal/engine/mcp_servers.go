package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type MCPServer struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Node        string            `json:"node"`
	Transport   string            `json:"transport"`
	Endpoint    string            `json:"endpoint,omitempty"`
	Bearer      string            `json:"bearer,omitempty"`
	Command     string            `json:"command"`
	Args        []string          `json:"args"`
	Cwd         string            `json:"cwd,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	EnvKeys     []string          `json:"env_keys,omitempty"`
	OAuthStatus string            `json:"oauth_status,omitempty"`
	HasBearer   bool              `json:"has_bearer,omitempty"`
	Revision    int64             `json:"revision"`
	Enabled     bool              `json:"enabled"`
	Agents      []string          `json:"agents"`
}

func (s *Store) AddMCPServer(p Principal, v MCPServer) (MCPServer, error) {
	return s.addMCPServer(p, v)
}

var mcpEnvKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (s *Store) validateMCPConfig(v MCPServer) (MCPServer, error) {
	v.Name = strings.TrimSpace(v.Name)
	if v.Name == "" || len(v.Name) > 100 || len(v.Args) > 64 || len(v.Command) > 4096 {
		return v, errors.New("invalid server name or command")
	}
	for _, a := range v.Args {
		if len(a) > 8192 || strings.ContainsRune(a, 0) {
			return v, errors.New("invalid argument")
		}
	}
	if v.Transport == "" {
		v.Transport = "stdio"
	}
	if v.Node == "" {
		v.Node = "local"
	}
	if len(v.Env) > 64 || len(v.Cwd) > 4096 || strings.ContainsAny(v.Cwd, "\x00\r\n") {
		return v, errors.New("invalid MCP environment or directory")
	}
	for k, val := range v.Env {
		if !mcpEnvKey.MatchString(k) || len(val) > 8192 || strings.ContainsRune(val, 0) {
			return v, errors.New("invalid MCP environment")
		}
	}
	switch v.Transport {
	case "stdio":
		if v.Node != "local" || v.Endpoint != "" || v.Bearer != "" {
			return v, errors.New("stdio does not accept HTTP configuration")
		}
		if v.Cwd != "" {
			if !filepath.IsAbs(v.Cwd) {
				return v, errors.New("MCP working directory must be absolute")
			}
			st, e := os.Stat(v.Cwd)
			if e != nil || !st.IsDir() {
				return v, errors.New("MCP working directory not found")
			}
		}
		if v.Cwd != "" && strings.Contains(v.Command, "/") && !filepath.IsAbs(v.Command) {
			v.Command = filepath.Join(v.Cwd, v.Command)
		}
		bin, e := executable(v.Command)
		if e != nil {
			return v, errors.New("MCP executable not found")
		}
		v.Command = bin
	case "ssh":
		n, e := s.Node(v.Node)
		if e != nil || !n.IsNativeSSH() {
			return v, errors.New("select a Native or Reliable SSH terminal")
		}
		if v.Command == "" || strings.ContainsRune(v.Command, 0) || v.Endpoint != "" || v.Bearer != "" || (v.Cwd != "" && !strings.HasPrefix(v.Cwd, "/")) {
			return v, errors.New("invalid SSH MCP configuration")
		}
	case "http":
		if v.Node != "local" {
			return v, errors.New("HTTP connection is owned by the gateway")
		}
		u, e := url.Parse(v.Endpoint)
		if e != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" || len(v.Endpoint) > 4096 {
			return v, errors.New("enter a valid HTTP MCP endpoint")
		}
		if v.Command != "" || len(v.Args) > 0 || v.Cwd != "" || len(v.Env) > 0 || len(v.Bearer) > 8192 || strings.ContainsAny(v.Bearer, "\r\n\x00") {
			return v, errors.New("invalid HTTP configuration")
		}
		if v.Bearer != "" && u.Scheme != "https" {
			ip := net.ParseIP(u.Hostname())
			if u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
				return v, errors.New("bearer credentials require HTTPS or loopback")
			}
		}
	default:
		return v, errors.New("unknown MCP transport")
	}
	return v, nil
}
func (s *Store) addMCPServer(p Principal, v MCPServer) (MCPServer, error) {
	if !p.Admin {
		return v, ErrDenied
	}
	v, e := s.validateMCPConfig(v)
	if e != nil {
		return MCPServer{}, e
	}
	v.Revision = 1
	env, e := json.Marshal(v.Env)
	if e != nil {
		return MCPServer{}, e
	}
	id, e := Random(12)
	if e != nil {
		return v, e
	}
	v.ID = "mcp-" + id
	v.Enabled = false
	v.Agents = []string{}
	args, e := json.Marshal(v.Args)
	if e != nil {
		return v, e
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return v, e
	}
	defer tx.Rollback()
	if _, e = tx.Exec("INSERT INTO mcp_servers(id,name,command,args,transport,endpoint,bearer,node,cwd,env,revision) VALUES(?,?,?,?,?,?,?,?,?,?,?)", v.ID, v.Name, v.Command, string(args), v.Transport, v.Endpoint, v.Bearer, v.Node, v.Cwd, string(env), v.Revision); e != nil {
		return v, e
	}
	if _, e = tx.Exec("INSERT INTO capability_bindings VALUES(?,?,0,'unknown','',0)", v.ID, v.Node); e != nil {
		return v, e
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "mcp.register", v.ID); e != nil {
		return v, e
	}
	return publicMCPConfig(v), tx.Commit()
}

// MCPServerCatalogEntry is a discovery-only projection. It never loads
// command arguments, bearer tokens, OAuth state or environment values.
type MCPServerCatalogEntry struct {
	ID, Name, Node string
	Revision       int64
}

func (s *Store) MCPServerCatalog(p Principal, node string) ([]MCPServerCatalogEntry, error) {
	if p.Delegated {
		return nil, ErrDenied
	}
	fresh, e := s.CurrentPrincipal(p)
	if e != nil {
		return nil, e
	}
	if !fresh.Admin {
		if _, e = s.Workspace(fresh, fresh.Workspace); e != nil {
			return []MCPServerCatalogEntry{}, nil
		}
	}
	q := `SELECT m.id,m.name,m.node,m.revision FROM mcp_servers m
	JOIN capability_bindings b ON b.capability=m.id AND b.node=m.node
	WHERE b.enabled=1
	AND (m.transport<>'ssh' OR EXISTS(SELECT 1 FROM nodes n WHERE n.name=m.node AND n.mode IN ('ssh','reliable_ssh')))`
	args := []any{}
	if !fresh.Admin {
		q += " AND EXISTS(SELECT 1 FROM capability_grants g WHERE g.actor=? AND g.capability=m.id AND g.node=m.node AND g.enabled=1)"
		args = append(args, fresh.Name)
	}
	if node != "" {
		q += " AND m.node=?"
		args = append(args, node)
	}
	rows, e := s.DB.Query(q+" ORDER BY m.name,m.id", args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []MCPServerCatalogEntry{}
	for rows.Next() {
		var v MCPServerCatalogEntry
		if e = rows.Scan(&v.ID, &v.Name, &v.Node, &v.Revision); e != nil {
			return nil, e
		}
		if p.AllowsNode(v.Node) && fresh.AllowsNode(v.Node) {
			out = append(out, v)
		}
	}
	return out, rows.Err()
}

func (s *Store) MCPServers(p Principal) ([]MCPServer, error) {
	if !p.Admin {
		return nil, ErrDenied
	}
	rows, e := s.DB.Query("SELECT m.id,m.name,m.command,m.args,b.enabled,m.transport,m.endpoint,m.node,m.cwd,m.env,m.bearer,m.revision FROM mcp_servers m JOIN capability_bindings b ON b.capability=m.id AND b.node=m.node ORDER BY m.name,m.id")
	if e != nil {
		return nil, e
	}
	out := []MCPServer{}
	for rows.Next() {
		var v MCPServer
		var args, env string
		if e = rows.Scan(&v.ID, &v.Name, &v.Command, &args, &v.Enabled, &v.Transport, &v.Endpoint, &v.Node, &v.Cwd, &env, &v.Bearer, &v.Revision); e != nil {
			rows.Close()
			return nil, e
		}
		if e = json.Unmarshal([]byte(args), &v.Args); e != nil {
			rows.Close()
			return nil, e
		}
		if e = json.Unmarshal([]byte(env), &v.Env); e != nil {
			rows.Close()
			return nil, e
		}
		v = publicMCPConfig(v)
		v.Agents = []string{}
		out = append(out, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
	}
	for i := range out {
		if out[i].Transport != "http" {
			continue
		}
		v, e := s.MCPOAuth(out[i].ID)
		if errors.Is(e, ErrNotFound) {
			continue
		}
		if e != nil {
			return nil, e
		}
		out[i].OAuthStatus = v.Status(time.Now().Unix())
	}
	rows, e = s.DB.Query("SELECT g.capability,g.actor FROM capability_grants g JOIN clients c ON c.name=g.actor AND c.revoked=0 WHERE g.enabled=1")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var id, a string
		if e = rows.Scan(&id, &a); e != nil {
			return nil, e
		}
		for i := range out {
			if out[i].ID == id {
				out[i].Agents = append(out[i].Agents, a)
			}
		}
	}
	return out, rows.Err()
}
func (s *Store) MCPServer(id string) (MCPServer, error) {
	var v MCPServer
	var args, env string
	e := s.DB.QueryRow("SELECT m.id,m.name,m.command,m.args,b.enabled,m.transport,m.endpoint,m.bearer,m.node,m.cwd,m.env,m.revision FROM mcp_servers m JOIN capability_bindings b ON b.capability=m.id AND b.node=m.node WHERE m.id=?", id).Scan(&v.ID, &v.Name, &v.Command, &args, &v.Enabled, &v.Transport, &v.Endpoint, &v.Bearer, &v.Node, &v.Cwd, &env, &v.Revision)
	if errors.Is(e, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	if e != nil {
		return v, e
	}
	if e = json.Unmarshal([]byte(args), &v.Args); e == nil {
		e = json.Unmarshal([]byte(env), &v.Env)
	}
	return v, e
}
func (s *Store) DeleteMCPServer(p Principal, id string) error {
	if !p.Admin {
		return ErrDenied
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if _, e = tx.Exec("DELETE FROM mcp_oauth WHERE id=?", id); e != nil {
		return e
	}
	r, e := tx.Exec("DELETE FROM mcp_servers WHERE id=?", id)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if _, e = tx.Exec("DELETE FROM capability_grants WHERE capability=?", id); e != nil {
		return e
	}
	if _, e = tx.Exec("DELETE FROM capability_bindings WHERE capability=?", id); e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "mcp.remove", id); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	s.CancelMCPJobsFor("", id)
	return nil
}

func publicMCPConfig(v MCPServer) MCPServer {
	v.HasBearer = v.Bearer != ""
	v.Bearer = ""
	v.EnvKeys = nil
	for k := range v.Env {
		v.EnvKeys = append(v.EnvKeys, k)
	}
	slices.Sort(v.EnvKeys)
	v.Env = nil
	return v
}

type MCPServerEdit struct {
	Revision  int64             `json:"revision"`
	Name      string            `json:"name"`
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Endpoint  string            `json:"endpoint"`
	Cwd       string            `json:"cwd"`
	Env       map[string]string `json:"env,omitempty"`
	RemoveEnv []string          `json:"remove_env,omitempty"`
	Bearer    *string           `json:"bearer,omitempty"`
}

func (s *Store) EditMCPServer(p Principal, id string, in MCPServerEdit) (MCPServer, error) {
	if !p.Admin {
		return MCPServer{}, ErrDenied
	}
	v, e := s.MCPServer(id)
	if e != nil {
		return MCPServer{}, e
	}
	if v.Enabled || in.Revision != v.Revision {
		return MCPServer{}, errors.New("disable server and refresh configuration before editing")
	}
	if v.Endpoint != in.Endpoint && v.Bearer != "" && in.Bearer == nil {
		return MCPServer{}, errors.New("更换 HTTP 地址时必须明确清除或重新填写 Bearer")
	}
	v.Name = in.Name
	v.Command = in.Command
	v.Args = in.Args
	v.Endpoint = in.Endpoint
	v.Cwd = in.Cwd
	v.Env = maps.Clone(v.Env)
	if v.Env == nil {
		v.Env = map[string]string{}
	}
	for _, k := range in.RemoveEnv {
		delete(v.Env, k)
	}
	for k, val := range in.Env {
		v.Env[k] = val
	}
	if in.Bearer != nil {
		v.Bearer = *in.Bearer
	}
	v, e = s.validateMCPConfig(v)
	if e != nil {
		return MCPServer{}, e
	}
	args, _ := json.Marshal(v.Args)
	env, _ := json.Marshal(v.Env)
	tx, e := s.DB.Begin()
	if e != nil {
		return MCPServer{}, e
	}
	defer tx.Rollback()
	r, e := tx.Exec(`UPDATE mcp_servers SET name=?,command=?,args=?,endpoint=?,bearer=?,cwd=?,env=?,revision=revision+1 WHERE id=? AND revision=? AND NOT EXISTS(SELECT 1 FROM mcp_oauth o WHERE o.id=mcp_servers.id) AND EXISTS(SELECT 1 FROM capability_bindings b WHERE b.capability=mcp_servers.id AND b.node=mcp_servers.node AND b.enabled=0)`, v.Name, v.Command, string(args), v.Endpoint, v.Bearer, v.Cwd, string(env), id, in.Revision)
	if e != nil {
		return MCPServer{}, e
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return MCPServer{}, errors.New("configuration changed; refresh before editing")
	}
	if e = resetMCPConfiguration(tx, id); e != nil {
		return MCPServer{}, e
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "mcp.edit", id); e != nil {
		return MCPServer{}, e
	}
	if e = tx.Commit(); e != nil {
		return MCPServer{}, e
	}
	s.CancelMCPJobsFor("", id)
	v.Revision++
	return publicMCPConfig(v), nil
}

func resetMCPConfiguration(tx *sql.Tx, id string) error {
	if _, e := tx.Exec("DELETE FROM capability_grants WHERE capability=?", id); e != nil {
		return e
	}
	_, e := tx.Exec("UPDATE capability_bindings SET enabled=0,state='unknown',version='',checked_at=0 WHERE capability=?", id)
	return e
}

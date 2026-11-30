package engine

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"
)

type MCPServer struct {
	Source    *ResourceOrigin `json:"source,omitempty"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Node      string          `json:"node"`
	Transport string          `json:"transport"`
	Endpoint  string          `json:"endpoint,omitempty"`
	Bearer    string          `json:"bearer,omitempty"`
	Command   string          `json:"command"`
	Args      []string        `json:"args"`
	Enabled   bool            `json:"enabled"`
	Agents    []string        `json:"agents"`
}

func (s *Store) AddMCPServer(p Principal, v MCPServer) (MCPServer, error) {
	v.Source = nil
	return s.addMCPServer(p, v)
}
func (s *Store) ImportDiscoveredMCP(p Principal, v MCPServer, origin ResourceOrigin) (MCPServer, error) {
	v.Source = &origin
	return s.addMCPServer(p, v)
}
func (s *Store) addMCPServer(p Principal, v MCPServer) (MCPServer, error) {
	if !p.Admin {
		return v, ErrDenied
	}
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
	switch v.Transport {
	case "stdio":
		if v.Node != "local" || v.Endpoint != "" || v.Bearer != "" {
			return v, errors.New("stdio does not accept HTTP configuration")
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
		if v.Command == "" || strings.ContainsRune(v.Command, 0) || v.Endpoint != "" || v.Bearer != "" {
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
		if v.Command != "" || len(v.Args) > 0 || len(v.Bearer) > 8192 || strings.ContainsAny(v.Bearer, "\r\n\x00") {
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
	key, meta, e := resourceOriginFields(v.Source)
	if e != nil {
		return v, e
	}
	if _, e = tx.Exec("INSERT INTO mcp_servers(id,name,command,args,transport,endpoint,bearer,node,source_key,source_meta) VALUES(?,?,?,?,?,?,?,?,?,?)", v.ID, v.Name, v.Command, string(args), v.Transport, v.Endpoint, v.Bearer, v.Node, key, meta); e != nil {
		return v, e
	}
	if _, e = tx.Exec("INSERT INTO capability_bindings VALUES(?,?,0,'unknown','',0)", v.ID, v.Node); e != nil {
		return v, e
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "mcp.register", v.ID); e != nil {
		return v, e
	}
	v.Bearer = ""
	return v, tx.Commit()
}
func (s *Store) MCPServers(p Principal) ([]MCPServer, error) {
	if !p.Admin {
		return nil, ErrDenied
	}
	rows, e := s.DB.Query("SELECT m.id,m.name,m.command,m.args,b.enabled,m.transport,m.endpoint,m.node,m.source_meta FROM mcp_servers m JOIN capability_bindings b ON b.capability=m.id AND b.node=m.node ORDER BY m.name,m.id")
	if e != nil {
		return nil, e
	}
	out := []MCPServer{}
	for rows.Next() {
		var v MCPServer
		var args, meta string
		if e = rows.Scan(&v.ID, &v.Name, &v.Command, &args, &v.Enabled, &v.Transport, &v.Endpoint, &v.Node, &meta); e != nil {
			rows.Close()
			return nil, e
		}
		if e = json.Unmarshal([]byte(args), &v.Args); e != nil {
			rows.Close()
			return nil, e
		}
		v.Source = decodeResourceOrigin(meta)
		v.Agents = []string{}
		out = append(out, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, e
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
	var args string
	e := s.DB.QueryRow("SELECT m.id,m.name,m.command,m.args,b.enabled,m.transport,m.endpoint,m.bearer,m.node FROM mcp_servers m JOIN capability_bindings b ON b.capability=m.id AND b.node=m.node WHERE m.id=?", id).Scan(&v.ID, &v.Name, &v.Command, &args, &v.Enabled, &v.Transport, &v.Endpoint, &v.Bearer, &v.Node)
	if errors.Is(e, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	if e != nil {
		return v, e
	}
	e = json.Unmarshal([]byte(args), &v.Args)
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
	return tx.Commit()
}

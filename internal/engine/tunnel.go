package engine

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func isLowerAlnumRun(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

var tunnelIDPattern = asciiMatcher(func(s string) bool {
	rest, ok := strings.CutPrefix(s, "tunnel_")
	if !ok {
		return false
	}
	if len(rest) == 32 {
		return isLowerAlnumRun(rest)
	}
	if len(rest) == 37 && rest[4] == '_' {
		return isLowerAlnumRun(rest[:4]) && isLowerAlnumRun(rest[5:])
	}
	return false
})

type Tunnel struct {
	Name      string `json:"name"`
	Workspace string `json:"workspace"`
	TunnelID  string `json:"tunnel_id"`
	Enabled   bool   `json:"enabled"`
	Revoked   bool   `json:"revoked"`
}
type TunnelCreate struct {
	Name       string        `json:"name"`
	Workspace  string        `json:"workspace"`
	TunnelID   string        `json:"tunnel_id"`
	RuntimeKey string        `json:"runtime_key"`
	Grants     *ClientGrants `json:"grants,omitempty"`
}

func (s *Store) TunnelDir(name string) string {
	return filepath.Join(s.Dir, "integrations", "chatgpt", name)
}

func (s *Store) CreateTunnel(p Principal, v TunnelCreate) (Tunnel, error) {
	t := Tunnel{Name: v.Name, Workspace: v.Workspace, TunnelID: strings.TrimSpace(v.TunnelID), Enabled: true}
	if !p.Admin {
		return t, ErrDenied
	}
	if !validName.MatchString(t.Name) || t.Name == "local-admin" {
		return t, errors.New("客户端名称无效")
	}
	if !tunnelIDPattern.MatchString(t.TunnelID) {
		return t, errors.New("隧道 ID 格式应为 tunnel_ 加 32 位小写字母或数字（可带 4 位命名空间）")
	}
	key, err := validateRuntimeKey(v.RuntimeKey)
	if err != nil {
		return t, err
	}
	if _, err := s.Workspace(p, t.Workspace); err != nil {
		return t, err
	}
	grants := DefaultClientGrants()
	if v.Grants != nil {
		grants = *v.Grants
	}
	token, err := Random(32)
	if err != nil {
		return t, err
	}
	token = "mt_" + token
	tx, err := s.DB.Begin()
	if err != nil {
		return t, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	if _, err = tx.Exec("INSERT INTO clients(name,workspace,digest,created) VALUES(?,?,?,?)", t.Name, t.Workspace, digest(token), now); err != nil {
		return t, errors.New("客户端名称已存在或无法保存")
	}
	if err = saveGrantsTx(tx, t.Name, grants); err != nil {
		return t, err
	}
	if _, err = tx.Exec("INSERT INTO tunnels(name,tunnel_id,enabled) VALUES(?,?,1)", t.Name, t.TunnelID); err != nil {
		return t, errors.New("隧道 ID 已绑定或无法保存")
	}
	dir := s.TunnelDir(t.Name)
	if err = os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return t, err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return t, errors.New("无法创建私有连接目录")
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(dir)
		}
	}()
	if err = privateFile(filepath.Join(dir, "runtime.key"), []byte(key+"\n")); err != nil {
		return t, err
	}
	if err = privateFile(filepath.Join(dir, "mcp.token"), []byte(token+"\n")); err != nil {
		return t, err
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", now, p.Name, "tunnel.create", t.Name); err != nil {
		return t, err
	}
	if err = tx.Commit(); err != nil {
		return t, err
	}
	committed = true
	return t, nil
}

const tunnelSelect = "SELECT c.name,c.workspace,t.tunnel_id,t.enabled,c.revoked FROM tunnels t JOIN clients c ON c.name=t.name"

func scanTunnel(row interface{ Scan(...any) error }) (Tunnel, error) {
	var t Tunnel
	err := row.Scan(&t.Name, &t.Workspace, &t.TunnelID, &t.Enabled, &t.Revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}
func (s *Store) Tunnel(p Principal, name string) (Tunnel, error) {
	if !p.Admin {
		return Tunnel{}, ErrDenied
	}
	return scanTunnel(s.DB.QueryRow(tunnelSelect+" WHERE c.name=?", name))
}
func (s *Store) Tunnels(p Principal) ([]Tunnel, error) {
	if !p.Admin {
		return nil, ErrDenied
	}
	rows, err := s.DB.Query(tunnelSelect + " ORDER BY c.name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Tunnel{}
	for rows.Next() {
		t, e := scanTunnel(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
func (s *Store) EnableTunnel(p Principal, name string, enabled bool) error {
	t, err := s.Tunnel(p, name)
	if err != nil {
		return err
	}
	if t.Revoked && enabled {
		return errors.New("客户端已撤销，请创建新的连接")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec("UPDATE tunnels SET enabled=? WHERE name=? AND (?=0 OR EXISTS(SELECT 1 FROM clients WHERE name=? AND revoked=0))", enabled, name, enabled, name)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return ErrDenied
	}
	action := "tunnel.stop"
	if enabled {
		action = "tunnel.start"
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, action, name); err != nil {
		return err
	}
	return tx.Commit()
}

func validateRuntimeKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if len(key) < 16 || len(key) > 4096 || strings.ContainsAny(key, " \t\r\n\x00") {
		return "", errors.New("请输入有效的运行时 API Key")
	}
	return key, nil
}
func (s *Store) RotateTunnelKey(p Principal, name, raw string) error {
	t, e := s.Tunnel(p, name)
	if e != nil {
		return e
	}
	if t.Revoked {
		return ErrDenied
	}
	key, e := validateRuntimeKey(raw)
	if e != nil {
		return e
	}
	dir := s.TunnelDir(name)
	f, e := os.CreateTemp(dir, ".key-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.WriteString(key + "\n"); e != nil {
		f.Close()
		return e
	}
	if e = f.Sync(); e != nil {
		f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	if e = os.Rename(f.Name(), filepath.Join(dir, "runtime.key")); e != nil {
		return e
	}
	return s.Audit(p.Name, "tunnel.rotate-key", name)
}

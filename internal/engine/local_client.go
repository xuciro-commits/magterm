package engine

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

var LocalProviders = []string{"gemini", "claude", "codex", "cursor", "vscode"}

type LocalClient struct {
	Name      string `json:"name"`
	Workspace string `json:"workspace"`
	Provider  string `json:"provider"`
	LastSeen  int64  `json:"last_seen"`
	Revoked   bool   `json:"revoked"`
}

func LocalTokenPath(home, name string) (string, error) {
	if !validName.MatchString(name) || name == "local-admin" {
		return "", errors.New("客户端名称无效")
	}
	return filepath.Join(home, "integrations", "local", name, "mcp.token"), nil
}
func ReadLocalToken(home, name string) (string, error) {
	path, e := LocalTokenPath(home, name)
	if e != nil {
		return "", e
	}
	st, e := os.Lstat(path)
	if e != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		return "", errors.New("本地客户端令牌不存在或权限不安全，请检查授权")
	}
	b, e := os.ReadFile(path)
	if e != nil {
		return "", e
	}
	token := strings.TrimSpace(string(b))
	if !strings.HasPrefix(token, "qr_") || len(token) != 67 {
		return "", errors.New("本地客户端令牌无效")
	}
	return token, nil
}

func (s *Store) CreateLocalClient(p Principal, name, workspace, provider string) (LocalClient, error) {
	v := LocalClient{Name: name, Workspace: workspace, Provider: provider}
	if !p.Admin {
		return v, ErrDenied
	}
	if !slices.Contains(LocalProviders, provider) {
		return v, errors.New("不支持的本地客户端类型")
	}
	path, e := LocalTokenPath(s.Dir, name)
	if e != nil {
		return v, e
	}
	if _, e = s.Workspace(p, workspace); e != nil {
		return v, e
	}
	token, e := Random(32)
	if e != nil {
		return v, e
	}
	token = "qr_" + token
	tx, e := s.DB.Begin()
	if e != nil {
		return v, e
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	if _, e = tx.Exec("INSERT INTO clients(name,workspace,digest,created) VALUES(?,?,?,?)", name, workspace, digest(token), now); e != nil {
		return v, errors.New("客户端名称已存在或无法保存")
	}
	if _, e = tx.Exec("INSERT INTO local_clients(name,provider) VALUES(?,?)", name, provider); e != nil {
		return v, e
	}
	if e = os.MkdirAll(filepath.Dir(filepath.Dir(path)), 0700); e != nil {
		return v, e
	}
	dir := filepath.Dir(path)
	if e = os.Mkdir(dir, 0700); e != nil {
		return v, errors.New("无法创建本地客户端私有目录")
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(dir)
		}
	}()
	if e = privateFile(path, []byte(token+"\n")); e != nil {
		return v, e
	}
	if _, e = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", now, p.Name, "local-client.create", name); e != nil {
		return v, e
	}
	if e = tx.Commit(); e != nil {
		return v, e
	}
	committed = true
	return v, nil
}
func (s *Store) LocalClients(p Principal) ([]LocalClient, error) {
	if !p.Admin {
		return nil, ErrDenied
	}
	rows, e := s.DB.Query("SELECT c.name,c.workspace,l.provider,l.last_seen,c.revoked FROM local_clients l JOIN clients c ON c.name=l.name ORDER BY c.name")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []LocalClient{}
	for rows.Next() {
		var v LocalClient
		if e = rows.Scan(&v.Name, &v.Workspace, &v.Provider, &v.LastSeen, &v.Revoked); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) LocalSeen(p Principal) error {
	if p.Admin {
		return ErrDenied
	}
	r, e := s.DB.Exec("UPDATE local_clients SET last_seen=? WHERE name=? AND EXISTS(SELECT 1 FROM clients WHERE name=? AND revoked=0)", time.Now().UnixMilli(), p.Name, p.Name)
	if e != nil {
		return e
	}
	n, _ := r.RowsAffected()
	if n == 0 {
		return ErrDenied
	}
	return nil
}
func (s *Store) RemoveLocalToken(name string) error {
	path, e := LocalTokenPath(s.Dir, name)
	if e != nil {
		return e
	}
	e = os.Remove(path)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	return e
}

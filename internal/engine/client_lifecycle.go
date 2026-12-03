package engine

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

func RemoteIngressTokenPath(home, name string) (string, error) {
	if !validName.MatchString(name) || name == "local-admin" {
		return "", errors.New("客户端名称无效")
	}
	return filepath.Join(home, "integrations", "remote", name, "mcp.token"), nil
}

func ReadRemoteIngressToken(home, name string) (string, error) {
	path, e := RemoteIngressTokenPath(home, name)
	if e != nil {
		return "", e
	}
	st, e := os.Lstat(path)
	if e != nil || !st.Mode().IsRegular() || hasInsecurePerm(st.Mode()) {
		return "", errors.New("远程客户端令牌不存在")
	}
	b, e := os.ReadFile(path)
	if e != nil {
		return "", e
	}
	tok := strings.TrimSpace(string(b))
	if !strings.HasPrefix(tok, "mt_") || len(tok) != 67 {
		return "", errors.New("远程客户端令牌格式无效")
	}
	return tok, nil
}

func writePrivateAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func (s *Store) SaveRemoteIngressToken(name, token string) error {
	path, e := RemoteIngressTokenPath(s.Dir, name)
	if e != nil {
		return e
	}
	return writePrivateAtomic(path, []byte(strings.TrimSpace(token)+"\n"))
}

func (s *Store) RemoveRemoteIngressToken(name string) error {
	path, e := RemoteIngressTokenPath(s.Dir, name)
	if e != nil {
		return e
	}
	_ = os.Remove(path)
	_ = os.Remove(filepath.Dir(path))
	return nil
}

func (s *Store) RotateClientToken(p Principal, name string) (string, error) {
	if !p.Admin {
		return "", ErrDenied
	}
	if !validName.MatchString(name) || name == "local-admin" {
		return "", errors.New("客户端名称无效")
	}
	tok, err := Random(32)
	if err != nil {
		return "", err
	}
	tok = "mt_" + tok
	tx, err := s.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var allowRemote bool
	if err = tx.QueryRow(`SELECT COALESCE(g.allow_remote_ingress, 0)
		FROM clients c LEFT JOIN client_grants g ON g.name = c.name
		WHERE c.name=? AND c.revoked=0`, name).Scan(&allowRemote); err != nil {
		return "", ErrNotFound
	}
	if _, err = tx.Exec("UPDATE clients SET digest=? WHERE name=? AND revoked=0", digest(tok), name); err != nil {
		return "", err
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "client.rotate-token", name); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	if allowRemote {
		_ = s.SaveRemoteIngressToken(name, tok)
	}
	return tok, nil
}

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
	if e = tx.Commit(); e != nil {
		return e
	}
	if grants != nil && !grants.AllowRemoteIngress {
		_ = s.RemoveRemoteIngressToken(name)
	}
	return nil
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
	if e = tx.Commit(); e != nil {
		return e
	}
	_ = s.RemoveRemoteIngressToken(name)
	return nil
}

// ClientPrincipalForOAuth resolves an active remote-ingress client by name and optionally
// verifies its current 16-char token digest prefix so revoking or rotating a client token
// immediately invalidates any stateless OAuth 2.1 access/refresh tokens bound to it.
func (s *Store) ClientPrincipalForOAuth(name, wantDigestPrefix string) (Principal, string, error) {
	if !validName.MatchString(name) || name == "local-admin" {
		return Principal{}, "", ErrDenied
	}
	var pr Principal
	var fullDigest, rawNodes string
	err := s.DB.QueryRow(`SELECT c.name, c.workspace, c.digest,
		COALESCE(g.allow_pty, 1),
		COALESCE(g.allowed_nodes, '["local"]'),
		COALESCE(g.allow_remote_ingress, 0),
		COALESCE(g.disallow_collab, 0)
		FROM clients c LEFT JOIN client_grants g ON g.name = c.name
		WHERE c.name=? AND c.revoked=0`, name).Scan(
		&pr.Name, &pr.Workspace, &fullDigest,
		&pr.Grants.AllowPTY, &rawNodes, &pr.Grants.AllowRemoteIngress, &pr.Grants.DisallowCollab,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, "", ErrDenied
	}
	if err != nil {
		return Principal{}, "", err
	}
	if !pr.Grants.AllowRemoteIngress || len(fullDigest) < 16 {
		return Principal{}, "", ErrDenied
	}
	prefix := fullDigest[:16]
	if wantDigestPrefix != "" && subtle.ConstantTimeCompare([]byte(prefix), []byte(wantDigestPrefix)) != 1 {
		return Principal{}, "", ErrDenied
	}
	_ = json.Unmarshal([]byte(rawNodes), &pr.Grants.AllowedNodes)
	pr.Grants = normalizeGrants(pr.Grants)
	return pr, prefix, nil
}

// EnsureDefaultRemoteMCPClient finds an active remote-ingress client (preferring "remote-mcp")
// or provisions "remote-mcp" when authorized by the local administrator during OAuth consent.
func (s *Store) EnsureDefaultRemoteMCPClient(p Principal) (string, string, error) {
	if !p.Admin {
		return "", "", ErrDenied
	}
	if _, pfx, err := s.ClientPrincipalForOAuth("remote-mcp", ""); err == nil {
		return "remote-mcp", pfx, nil
	}
	clients, err := s.Clients(p)
	if err == nil {
		for _, c := range clients {
			if !c.Revoked && c.Grants.AllowRemoteIngress {
				if _, pfx, e2 := s.ClientPrincipalForOAuth(c.Name, ""); e2 == nil {
					return c.Name, pfx, nil
				}
			}
		}
	}
	wss, err := s.Workspaces(p)
	wsName := ""
	if err == nil && len(wss) > 0 {
		wsName = wss[0].Name
	} else {
		home, hErr := os.UserHomeDir()
		if hErr != nil || home == "" {
			home = s.Dir
		}
		if w, aErr := s.AddWorkspace(p, Workspace{Name: "home", Root: home}); aErr == nil {
			wsName = w.Name
		}
	}
	if wsName == "" {
		return "", "", errors.New("请先创建一个工作目录")
	}
	name := "remote-mcp"
	if _, err := s.NewClientWithGrants(p, name, wsName, ClientGrants{
		AllowPTY:           true,
		AllowedNodes:       []string{"*"},
		AllowRemoteIngress: true,
	}); err != nil {
		name = "remote-mcp-oauth"
		_, _ = s.NewClientWithGrants(p, name, wsName, ClientGrants{
			AllowPTY:           true,
			AllowedNodes:       []string{"*"},
			AllowRemoteIngress: true,
		})
	}
	_, pfx, err := s.ClientPrincipalForOAuth(name, "")
	return name, pfx, err
}

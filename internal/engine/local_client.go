package engine

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

var LocalProviders = []string{"gemini", "claude", "codex", "cursor", "vscode"}

type LocalClient struct {
	Name          string       `json:"name"`
	Workspace     string       `json:"workspace"`
	Provider      string       `json:"provider"`
	LastSeen      int64        `json:"last_seen"`
	Revoked       bool         `json:"revoked"`
	State         string       `json:"state"`
	SessionCount  int          `json:"session_count"`
	ActiveJobs    int          `json:"active_jobs"`
	StatusMessage string       `json:"status_message"`
	Grants        ClientGrants `json:"grants"`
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
	if !strings.HasPrefix(token, "mt_") || len(token) != 67 {
		return "", errors.New("本地客户端令牌无效")
	}
	return token, nil
}

func (s *Store) CreateLocalClient(p Principal, name, workspace, provider string) (LocalClient, error) {
	return s.CreateLocalClientWithGrants(p, name, workspace, provider, DefaultClientGrants())
}

func (s *Store) CreateLocalClientWithGrants(p Principal, name, workspace, provider string, grants ClientGrants) (LocalClient, error) {
	grants = normalizeGrants(grants)
	v := LocalClient{Name: name, Workspace: workspace, Provider: provider, State: "awaiting", StatusMessage: "等待 MCP 会话完成初始化", Grants: grants}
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
	token = "mt_" + token
	tx, e := s.DB.Begin()
	if e != nil {
		return v, e
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	if _, e = tx.Exec("INSERT INTO clients(name,workspace,digest,created) VALUES(?,?,?,?)", name, workspace, digest(token), now); e != nil {
		return v, errors.New("客户端名称已存在或无法保存")
	}
	if e = saveGrantsTx(tx, name, grants); e != nil {
		return v, e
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
	cutoff := time.Now().Add(-LocalSessionTTL).UnixMilli()
	rows, e := s.DB.Query(`SELECT c.name,c.workspace,l.provider,l.last_seen,c.revoked,
 (SELECT count(*) FROM local_sessions x WHERE x.name=c.name AND x.closed_at=0 AND x.last_seen>=?),
 (SELECT count(*) FROM jobs j WHERE j.actor=c.name AND j.state IN ('starting','running')),
 COALESCE((SELECT x.closed_at FROM local_sessions x WHERE x.name=c.name ORDER BY CASE WHEN x.closed_at=0 THEN x.last_seen+? ELSE x.closed_at END DESC,x.id DESC LIMIT 1),-1),
 COALESCE(g.allow_pty, 1),
 COALESCE(g.allowed_nodes, '["local"]'),
 COALESCE(g.allow_remote_ingress, 0),
 COALESCE(g.confirm_before_exec, 0)
 FROM local_clients l
 JOIN clients c ON c.name=l.name
 LEFT JOIN client_grants g ON g.name=c.name
 ORDER BY c.name`, cutoff, LocalSessionTTL.Milliseconds())
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []LocalClient{}
	for rows.Next() {
		var v LocalClient
		var lastClosed int64
		var rawNodes string
		if e = rows.Scan(&v.Name, &v.Workspace, &v.Provider, &v.LastSeen, &v.Revoked, &v.SessionCount, &v.ActiveJobs, &lastClosed, &v.Grants.AllowPTY, &rawNodes, &v.Grants.AllowRemoteIngress, &v.Grants.ConfirmBeforeExec); e != nil {
			return nil, e
		}
		_ = json.Unmarshal([]byte(rawNodes), &v.Grants.AllowedNodes)
		v.Grants = normalizeGrants(v.Grants)
		switch {
		case v.Revoked:
			v.State = "revoked"
			v.StatusMessage = "客户端授权已撤销"
		case v.SessionCount > 0 && v.ActiveJobs > 0:
			v.State = "running"
			v.StatusMessage = "MCP 会话在线，存在活跃执行"
		case v.SessionCount > 0:
			v.State = "connected"
			v.StatusMessage = "MCP 会话在线"
		case lastClosed == 0:
			v.State = "disconnected"
			v.StatusMessage = "上次 MCP 会话已离线（心跳超时或宿主已退出），下次调用时会自动重连"
		case lastClosed > 0 && v.LastSeen > 0:
			v.State = "disconnected"
			v.StatusMessage = "MCP 会话已正常关闭"
		case v.LastSeen > 0:
			v.State = "disconnected"
			v.StatusMessage = "未检测到实时会话；旧版本适配器需重新启动"
		default:
			v.State = "awaiting"
			v.StatusMessage = "等待 MCP 会话完成初始化"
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

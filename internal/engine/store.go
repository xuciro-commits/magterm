package engine

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const Version = "0.4.0"
const MaxActive = 8
const MaxLogBytes = 16 << 20

var ErrNotFound = errors.New("未找到")
var ErrDenied = errors.New("未授权")
var ErrCapacity = errors.New("执行并发已达上限")
var validName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$")
var validJob = regexp.MustCompile("^[a-f0-9]{32}$")

type Workspace struct {
	Name     string   `json:"name"`
	Root     string   `json:"root"`
	Shell    bool     `json:"shell"`
	Programs []string `json:"programs"`
}

type Principal struct {
	Name      string
	Workspace string
	Admin     bool
}

func (p Principal) Allows(workspace string) bool { return p.Admin || p.Workspace == workspace }

type Client struct {
	Label     string `json:"label"`
	Name      string `json:"name"`
	Workspace string `json:"workspace"`
	Created   int64  `json:"created"`
	Revoked   bool   `json:"revoked"`
}

type Spec struct {
	Workspace string   `json:"workspace,omitempty"`
	Cwd       string   `json:"cwd,omitempty"`
	Command   string   `json:"command,omitempty"`
	Argv      []string `json:"argv,omitempty"`
	TimeoutS  int      `json:"timeout_s,omitempty"`
}

type Job struct {
	ID              string `json:"id"`
	Actor           string `json:"actor"`
	Spec            Spec   `json:"spec"`
	State           string `json:"state"`
	ExitCode        *int   `json:"exit_code,omitempty"`
	Error           string `json:"error,omitempty"`
	Created         int64  `json:"created"`
	Updated         int64  `json:"updated"`
	CancelRequested bool   `json:"cancel_requested"`
	Truncated       bool   `json:"truncated"`
}

func (j Job) Active() bool { return j.State == "starting" || j.State == "running" }

type Store struct {
	DB  *sql.DB
	Dir string
}

func DefaultDir() string {
	if d := os.Getenv("QUICKRUN_HOME"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".quickrun")
}

func Random(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func digest(token string) string { s := sha256.Sum256([]byte(token)); return hex.EncodeToString(s[:]) }

func privateFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err != nil {
		return err
	}
	return ce
}

func Open(dir string) (*Store, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err = os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	for _, n := range []string{"logs", "run"} {
		if err = os.MkdirAll(filepath.Join(dir, n), 0700); err != nil {
			return nil, err
		}
	}
	dbPath := filepath.Join(dir, "quickrun.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{DB: db, Dir: dir}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS workspaces(name TEXT PRIMARY KEY, root TEXT NOT NULL, shell INTEGER NOT NULL, programs TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS clients(name TEXT PRIMARY KEY, workspace TEXT NOT NULL REFERENCES workspaces(name), digest TEXT UNIQUE NOT NULL, created INTEGER NOT NULL, revoked INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS client_metadata(name TEXT PRIMARY KEY REFERENCES clients(name), label TEXT NOT NULL, deleted INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS local_clients(name TEXT PRIMARY KEY REFERENCES clients(name), provider TEXT NOT NULL, last_seen INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS local_sessions(name TEXT NOT NULL REFERENCES local_clients(name) ON DELETE CASCADE, id TEXT NOT NULL, last_seen INTEGER NOT NULL, closed_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(name,id));
 CREATE INDEX IF NOT EXISTS local_sessions_name_seen ON local_sessions(name,last_seen);
 CREATE TABLE IF NOT EXISTS tunnels(name TEXT PRIMARY KEY REFERENCES clients(name), tunnel_id TEXT UNIQUE NOT NULL, enabled INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS jobs(id TEXT PRIMARY KEY, workspace TEXT NOT NULL REFERENCES workspaces(name), actor TEXT NOT NULL, spec TEXT NOT NULL, state TEXT NOT NULL, exit_code INTEGER, error TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL, updated INTEGER NOT NULL, cancel_requested INTEGER NOT NULL DEFAULT 0, truncated INTEGER NOT NULL DEFAULT 0);
 CREATE INDEX IF NOT EXISTS jobs_workspace_created ON jobs(workspace, created DESC);
 CREATE INDEX IF NOT EXISTS jobs_state ON jobs(state);
 CREATE INDEX IF NOT EXISTS jobs_actor_state ON jobs(actor,state);
 CREATE TABLE IF NOT EXISTS audit(id INTEGER PRIMARY KEY, at INTEGER NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL, target TEXT NOT NULL);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	if err = os.Chmod(dbPath, 0600); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }
func (s *Store) AdminToken() (string, error) {
	p := filepath.Join(s.Dir, "admin.token")
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		t, e := Random(32)
		if e != nil {
			return "", e
		}
		if e = privateFile(p, []byte(t+"\n")); e != nil && !errors.Is(e, os.ErrExist) {
			return "", e
		}
		data, err = os.ReadFile(p)
	}
	if err != nil {
		return "", err
	}
	st, err := os.Stat(p)
	if err != nil || st.Mode().Perm()&0077 != 0 {
		return "", errors.New("管理员令牌文件权限必须为 0600")
	}
	t := strings.TrimSpace(string(data))
	if len(t) != 64 {
		return "", errors.New("管理员令牌无效")
	}
	return t, nil
}

func (s *Store) Auth(token, admin string) (Principal, error) {
	if token == "" {
		return Principal{}, ErrDenied
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(admin)) == 1 {
		return Principal{Name: "local-admin", Admin: true}, nil
	}
	var p Principal
	err := s.DB.QueryRow("SELECT name,workspace FROM clients WHERE digest=? AND revoked=0", digest(token)).Scan(&p.Name, &p.Workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrDenied
	}
	return p, err
}

func (s *Store) Audit(actor, action, target string) error {
	_, err := s.DB.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), actor, action, target)
	return err
}

func (s *Store) AddWorkspace(p Principal, w Workspace) (Workspace, error) {
	if !p.Admin {
		return w, ErrDenied
	}
	if !validName.MatchString(w.Name) {
		return w, errors.New("工作区名称须为 1–64 个英文字母、数字、连字符或下划线")
	}
	if !filepath.IsAbs(w.Root) {
		return w, errors.New("工作区根目录必须为绝对路径")
	}
	root, err := filepath.EvalSymlinks(w.Root)
	if err != nil {
		return w, err
	}
	st, err := os.Stat(root)
	if err != nil || !st.IsDir() {
		return w, errors.New("工作区根路径必须是目录")
	}
	if root == string(filepath.Separator) {
		return w, errors.New("不能将整个文件系统根目录设为工作区")
	}
	w.Root = root
	for _, prog := range w.Programs {
		if prog == "" || filepath.Base(prog) != prog || strings.ContainsAny(prog, "/\\ \t\n") {
			return w, errors.New("程序名称不能包含路径或空白字符")
		}
	}
	raw, _ := json.Marshal(w.Programs)
	tx, err := s.DB.Begin()
	if err != nil {
		return w, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO workspaces(name,root,shell,programs) VALUES(?,?,?,?)", w.Name, w.Root, w.Shell, string(raw)); err != nil {
		return w, err
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "workspace.create", w.Name); err != nil {
		return w, err
	}
	return w, tx.Commit()
}

func scanWorkspace(row interface{ Scan(...any) error }) (Workspace, error) {
	var w Workspace
	var raw string
	err := row.Scan(&w.Name, &w.Root, &w.Shell, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return w, ErrNotFound
	}
	if err != nil {
		return w, err
	}
	err = json.Unmarshal([]byte(raw), &w.Programs)
	return w, err
}
func (s *Store) Workspace(p Principal, name string) (Workspace, error) {
	if !p.Allows(name) {
		return Workspace{}, ErrDenied
	}
	return scanWorkspace(s.DB.QueryRow("SELECT name,root,shell,programs FROM workspaces WHERE name=?", name))
}
func (s *Store) Workspaces(p Principal) ([]Workspace, error) {
	q := "SELECT name,root,shell,programs FROM workspaces"
	var args []any
	if !p.Admin {
		q += " WHERE name=?"
		args = append(args, p.Workspace)
	}
	rows, err := s.DB.Query(q+" ORDER BY name", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Workspace{}
	for rows.Next() {
		w, e := scanWorkspace(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
func (s *Store) NewClient(p Principal, name, workspace string) (string, error) {
	if !p.Admin {
		return "", ErrDenied
	}
	if !validName.MatchString(name) || name == "local-admin" {
		return "", errors.New("客户端名称无效或已保留")
	}
	if _, err := s.Workspace(p, workspace); err != nil {
		return "", err
	}
	token, err := Random(32)
	if err != nil {
		return "", err
	}
	token = "qr_" + token
	tx, err := s.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO clients(name,workspace,digest,created) VALUES(?,?,?,?)", name, workspace, digest(token), time.Now().UnixMilli()); err != nil {
		return "", err
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "client.create", name); err != nil {
		return "", err
	}
	return token, tx.Commit()
}
func (s *Store) Clients(p Principal) ([]Client, error) {
	if !p.Admin {
		return nil, ErrDenied
	}
	rows, err := s.DB.Query("SELECT c.name,c.workspace,c.created,c.revoked,COALESCE(m.label,c.name) FROM clients c LEFT JOIN client_metadata m ON m.name=c.name WHERE COALESCE(m.deleted,0)=0 ORDER BY c.name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Client{}
	for rows.Next() {
		var c Client
		if err = rows.Scan(&c.Name, &c.Workspace, &c.Created, &c.Revoked, &c.Label); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
func (s *Store) Revoke(p Principal, name string) error {
	if !p.Admin {
		return ErrDenied
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.Exec("UPDATE clients SET revoked=1 WHERE name=?", name)
	if err != nil {
		return err
	}
	n, _ := r.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if _, err = tx.Exec("DELETE FROM local_sessions WHERE name=?", name); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE jobs SET cancel_requested=1 WHERE actor=? AND state IN ('starting','running')", name); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "client.revoke", name); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return s.RemoveLocalToken(name)
}

const jobCols = "id,actor,spec,state,exit_code,error,created,updated,cancel_requested,truncated"

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var j Job
	var raw string
	var code sql.NullInt64
	err := row.Scan(&j.ID, &j.Actor, &raw, &j.State, &code, &j.Error, &j.Created, &j.Updated, &j.CancelRequested, &j.Truncated)
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	if err != nil {
		return j, err
	}
	if code.Valid {
		n := int(code.Int64)
		j.ExitCode = &n
	}
	err = json.Unmarshal([]byte(raw), &j.Spec)
	return j, err
}
func (s *Store) Job(p Principal, id string) (Job, error) {
	if !validJob.MatchString(id) {
		return Job{}, ErrNotFound
	}
	j, err := scanJob(s.DB.QueryRow("SELECT "+jobCols+" FROM jobs WHERE id=?", id))
	if err != nil {
		return j, err
	}
	if !p.Allows(j.Spec.Workspace) {
		return Job{}, ErrNotFound
	}
	return j, nil
}
func (s *Store) Jobs(p Principal) ([]Job, error) {
	q := "SELECT " + jobCols + " FROM jobs"
	var args []any
	if !p.Admin {
		q += " WHERE workspace=?"
		args = append(args, p.Workspace)
	}
	rows, err := s.DB.Query(q+" ORDER BY (state IN ('starting','running')) DESC,created DESC LIMIT 200", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, e := scanJob(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
func (s *Store) Cancel(p Principal, id string) (Job, error) {
	j, err := s.Job(p, id)
	if err != nil {
		return j, err
	}
	if !j.Active() {
		return j, nil
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return j, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("UPDATE jobs SET cancel_requested=1 WHERE id=? AND state IN ('starting','running')", id); err != nil {
		return j, err
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "job.cancel", id); err != nil {
		return j, err
	}
	if err = tx.Commit(); err != nil {
		return j, err
	}
	return s.Job(p, id)
}
func (s *Store) Sweep() error {
	// Never signal a saved PID: it might belong to a different process after restart.
	now := time.Now().UnixMilli()
	_, err := s.DB.Exec("UPDATE jobs SET state='lost',error='Supervisor heartbeat expired; process outcome unknown',updated=? WHERE state IN ('starting','running') AND updated<?", now, now-30000)
	if err != nil {
		return err
	}
	return s.pruneLocalSessions(now)
}
func (s *Store) LogPath(id string) string { return filepath.Join(s.Dir, "logs", id+".log") }
func (s *Store) Log(p Principal, id string, offset int64, tail bool) (LogChunk, error) {
	j, err := s.Job(p, id)
	if err != nil {
		return LogChunk{}, err
	}
	f, err := os.Open(s.LogPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return LogChunk{Job: j}, nil
	}
	if err != nil {
		return LogChunk{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return LogChunk{}, err
	}
	size := st.Size()
	if tail {
		offset = max(0, size-65536)
	}
	if offset < 0 || offset > size {
		return LogChunk{}, fmt.Errorf("日志偏移量无效（大小 %d 字节）", size)
	}
	buf := make([]byte, min(65536, size-offset))
	n, err := f.ReadAt(buf, offset)
	if err != nil && n != len(buf) {
		return LogChunk{}, err
	}
	return LogChunk{Job: j, Text: strings.ToValidUTF8(string(buf[:n]), "�"), Offset: offset + int64(n), More: offset+int64(n) < size}, nil
}

type LogChunk struct {
	Job    Job    `json:"job"`
	Text   string `json:"text"`
	Offset int64  `json:"offset"`
	More   bool   `json:"more"`
}

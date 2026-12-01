package engine

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"magterm/internal/capability"
	_ "magterm/internal/sqlite"
)

const Version = "1.0.19"
const MaxActive = 16
const MaxLogBytes = 128 << 20
const InternalSSHWorkspace = "__ssh__"

var ErrNotFound = errors.New("未找到")
var ErrDenied = errors.New("未授权")
var ErrCapacity = errors.New("执行并发已达上限")

type asciiMatcher func(string) bool

func (m asciiMatcher) MatchString(s string) bool { return m(s) }

func isASCIIAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

var validName = asciiMatcher(func(s string) bool {
	if len(s) == 0 || len(s) > 64 || !isASCIIAlnum(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !isASCIIAlnum(c) && c != '_' && c != '-' {
			return false
		}
	}
	return true
})

var validJob = asciiMatcher(func(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < 32; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
})

var validEnvKey = asciiMatcher(func(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	c0 := s[0]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z') || c0 == '_') {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !isASCIIAlnum(c) && c != '_' {
			return false
		}
	}
	return true
})

type Workspace struct {
	Name     string   `json:"name"`
	Root     string   `json:"root"`
	Shell    bool     `json:"shell"`
	Programs []string `json:"programs"`
}

type ClientGrants struct {
	AllowPTY           bool     `json:"allow_pty"`
	AllowedNodes       []string `json:"allowed_nodes"`
	AllowRemoteIngress bool     `json:"allow_remote_ingress"`
	ConfirmBeforeExec  bool     `json:"confirm_before_exec"`
}

func DefaultClientGrants() ClientGrants {
	return ClientGrants{
		AllowPTY:           true,
		AllowedNodes:       []string{"local"},
		AllowRemoteIngress: false,
		ConfirmBeforeExec:  false,
	}
}

func OpenClientGrants() ClientGrants {
	return ClientGrants{
		AllowPTY:           true,
		AllowedNodes:       []string{"*"},
		AllowRemoteIngress: false,
		ConfirmBeforeExec:  false,
	}
}

// ValidDeviceRoute identifies one explicitly selected gateway and SSH child.
func ValidDeviceRoute(v string) bool {
	parent, child, ok := strings.Cut(v, "/")
	return ok && validName.MatchString(parent) && validName.MatchString(child) && parent != "local" && child != "local"
}

func normalizeGrants(g ClientGrants) ClientGrants {
	nodes := make([]string, 0, len(g.AllowedNodes))
	for _, n := range g.AllowedNodes {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if n == "*" {
			nodes = []string{"*"}
			break
		}
		if (n == "local" || validName.MatchString(n) || ValidDeviceRoute(n)) && !slices.Contains(nodes, n) {
			nodes = append(nodes, n)
		}
	}
	if g.AllowedNodes == nil {
		nodes = []string{"local"}
	}
	g.AllowedNodes = nodes
	return g
}

type Principal struct {
	Name      string
	Workspace string
	Admin     bool
	Grants    ClientGrants
	// Delegated is an internal, authenticated transport principal, not a client token.
	Delegated bool
}

func (p Principal) Allows(workspace string) bool { return p.Admin || p.Workspace == workspace }

func (p Principal) AllowsNode(node string) bool {
	node = strings.TrimSpace(node)
	if node == "" {
		node = "local"
	}
	if p.Admin && !p.Delegated {
		return true
	}
	if p.Grants.AllowedNodes == nil {
		return node == "local"
	}
	return slices.Contains(p.Grants.AllowedNodes, "*") || slices.Contains(p.Grants.AllowedNodes, node)
}

func (p Principal) CanUsePTY(w Workspace) bool {
	if !w.Shell {
		return false
	}
	return (p.Admin && !p.Delegated) || p.Grants.AllowPTY
}

type Client struct {
	Label     string       `json:"label"`
	Name      string       `json:"name"`
	Workspace string       `json:"workspace"`
	Created   int64        `json:"created"`
	Revoked   bool         `json:"revoked"`
	Grants    ClientGrants `json:"grants"`
}

type Spec struct {
	Node        string            `json:"node,omitempty"`
	Workspace   string            `json:"workspace,omitempty"`
	RequestID   string            `json:"request_id,omitempty"`
	Mode        string            `json:"mode,omitempty"`       // "exec" | "stream" | "pty"
	Persistent  bool              `json:"persistent,omitempty"` // true = persistent shell session
	Cwd         string            `json:"cwd,omitempty"`
	Command     string            `json:"command,omitempty"`
	Argv        []string          `json:"argv,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Stdin       string            `json:"stdin,omitempty"`
	StdinBase64 string            `json:"stdin_base64,omitempty"`
	StdinEOF    bool              `json:"stdin_eof,omitempty"`
	TimeoutS    int               `json:"timeout_s,omitempty"`
	NoTimeout   bool              `json:"no_timeout,omitempty"`
	Cols        uint16            `json:"cols,omitempty"`
	Rows        uint16            `json:"rows,omitempty"`
	Label       string            `json:"label,omitempty"`
}

type Job struct {
	ID              string `json:"id"`
	Node            string `json:"node,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
	Actor           string `json:"actor"`
	Spec            Spec   `json:"spec"`
	Mode            string `json:"mode"`
	Persistent      bool   `json:"persistent"`
	PID             int    `json:"pid,omitempty"`
	Cwd             string `json:"cwd,omitempty"`
	State           string `json:"state"`
	ExitCode        *int   `json:"exit_code,omitempty"`
	LastExit        *int   `json:"last_exit,omitempty"`
	CmdSeq          int64  `json:"cmd_seq,omitempty"`
	Signal          string `json:"signal,omitempty"`
	Cols            int    `json:"cols,omitempty"`
	Rows            int    `json:"rows,omitempty"`
	Error           string `json:"error,omitempty"`
	Created         int64  `json:"created"`
	Updated         int64  `json:"updated"`
	CancelRequested bool   `json:"cancel_requested"`
	Truncated       bool   `json:"truncated"`
}

func (j Job) Active() bool { return j.State == "starting" || j.State == "running" }

type Store struct {
	Callbacks         CallbackBroker
	FleetStatus       FleetStatusCache
	RelayStatus       RelayStatusCache
	Routes            RouteTrace
	MCP               MCPObservations
	CapabilityRuntime capability.Runtime
	MCPJobRuntime     MCPJobRuntime
	DB                *sql.DB
	Dir               string
	SSH               *SSHPool
	Mux               *SSHControlPool
	Broker            *StreamBroker
	ownsMux           bool
	sudoFileVault     bool
}

func DefaultDir() string {
	if d := os.Getenv("MAGTERM_HOME"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".magterm")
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

func ensureColumn(db *sql.DB, table, colDef string) {
	_, _ = db.Exec("ALTER TABLE " + table + " ADD COLUMN " + colDef)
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
	dbPath := filepath.Join(dir, "magterm.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{
		DB:      db,
		Dir:     dir,
		SSH:     NewSSHPool(),
		Mux:     NewSSHControlPool(dir),
		Broker:  NewStreamBroker(),
		ownsMux: true,
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS workspaces(name TEXT PRIMARY KEY, root TEXT NOT NULL, shell INTEGER NOT NULL, programs TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS clients(name TEXT PRIMARY KEY, workspace TEXT NOT NULL REFERENCES workspaces(name), digest TEXT UNIQUE NOT NULL, created INTEGER NOT NULL, revoked INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS client_metadata(name TEXT PRIMARY KEY REFERENCES clients(name), label TEXT NOT NULL, deleted INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS client_grants(name TEXT PRIMARY KEY REFERENCES clients(name) ON DELETE CASCADE, allow_pty INTEGER NOT NULL DEFAULT 1, allowed_nodes TEXT NOT NULL DEFAULT '["local"]', allow_remote_ingress INTEGER NOT NULL DEFAULT 0, confirm_before_exec INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS local_clients(name TEXT PRIMARY KEY REFERENCES clients(name), provider TEXT NOT NULL, last_seen INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS local_sessions(name TEXT NOT NULL REFERENCES local_clients(name) ON DELETE CASCADE, id TEXT NOT NULL, last_seen INTEGER NOT NULL, closed_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(name,id));
 CREATE INDEX IF NOT EXISTS local_sessions_name_seen ON local_sessions(name,last_seen);
 CREATE TABLE IF NOT EXISTS tunnels(name TEXT PRIMARY KEY REFERENCES clients(name), tunnel_id TEXT UNIQUE NOT NULL, enabled INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS jobs(id TEXT PRIMARY KEY, workspace TEXT NOT NULL REFERENCES workspaces(name), actor TEXT NOT NULL, spec TEXT NOT NULL, state TEXT NOT NULL, exit_code INTEGER, error TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL, updated INTEGER NOT NULL, cancel_requested INTEGER NOT NULL DEFAULT 0, truncated INTEGER NOT NULL DEFAULT 0);
 CREATE INDEX IF NOT EXISTS jobs_workspace_created ON jobs(workspace, created DESC);
 CREATE INDEX IF NOT EXISTS jobs_state ON jobs(state);
 CREATE INDEX IF NOT EXISTS jobs_actor_state ON jobs(actor,state);
 CREATE TABLE IF NOT EXISTS idempotency_keys(actor TEXT NOT NULL, request_id TEXT NOT NULL, job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE, created INTEGER NOT NULL, PRIMARY KEY(actor, request_id));
 CREATE TABLE IF NOT EXISTS nodes(name TEXT PRIMARY KEY, label TEXT NOT NULL, mode TEXT NOT NULL, url TEXT NOT NULL, ssh_target TEXT NOT NULL DEFAULT '', ssh_port INTEGER NOT NULL DEFAULT 22, remote_port INTEGER NOT NULL DEFAULT 18780, tags TEXT NOT NULL DEFAULT '[]', created INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS node_identity(name TEXT PRIMARY KEY REFERENCES nodes(name) ON DELETE CASCADE,id TEXT NOT NULL UNIQUE);
 INSERT OR IGNORE INTO node_identity(name,id) SELECT name,lower(hex(randomblob(16))) FROM nodes;
 CREATE TRIGGER IF NOT EXISTS node_identity_create AFTER INSERT ON nodes BEGIN INSERT INTO node_identity(name,id) VALUES(NEW.name,lower(hex(randomblob(16)))); END;
 CREATE TRIGGER IF NOT EXISTS node_identity_remove AFTER DELETE ON nodes BEGIN DELETE FROM node_identity WHERE name=OLD.name;
 UPDATE client_grants SET allowed_nodes=(SELECT json_group_array(value) FROM json_each(allowed_nodes) WHERE value<>OLD.name AND substr(value,1,length(OLD.name)+1)<>OLD.name||'/') WHERE EXISTS(SELECT 1 FROM json_each(allowed_nodes) WHERE value=OLD.name OR substr(value,1,length(OLD.name)+1)=OLD.name||'/');
 END;
 CREATE TABLE IF NOT EXISTS child_grant_identity(actor TEXT NOT NULL,route TEXT NOT NULL,parent_id TEXT NOT NULL,child_id TEXT NOT NULL,PRIMARY KEY(actor,route));
 CREATE TRIGGER IF NOT EXISTS child_grant_node_removed AFTER DELETE ON nodes BEGIN DELETE FROM child_grant_identity WHERE substr(route,1,length(OLD.name)+1)=OLD.name||'/'; END;
 CREATE TABLE IF NOT EXISTS device_invites(name TEXT PRIMARY KEY,label TEXT NOT NULL,role TEXT NOT NULL,digest TEXT NOT NULL,expires INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS callback_peers(name TEXT PRIMARY KEY REFERENCES nodes(name) ON DELETE CASCADE,role TEXT NOT NULL,digest TEXT UNIQUE NOT NULL);
 CREATE TABLE IF NOT EXISTS topology_cache(gateway TEXT PRIMARY KEY REFERENCES nodes(name) ON DELETE CASCADE,views TEXT NOT NULL,created INTEGER NOT NULL);
 CREATE TRIGGER IF NOT EXISTS topology_node_deleted AFTER DELETE ON nodes BEGIN DELETE FROM topology_cache WHERE gateway=OLD.name; END;
 CREATE TABLE IF NOT EXISTS relay_devices(name TEXT PRIMARY KEY,role TEXT NOT NULL,address TEXT NOT NULL,controller_seed TEXT NOT NULL,endpoint_id TEXT NOT NULL,endpoint_pin TEXT NOT NULL,binding TEXT NOT NULL DEFAULT '',expires INTEGER NOT NULL,next_id TEXT NOT NULL DEFAULT '',next_pin TEXT NOT NULL DEFAULT '',activation_ticket TEXT NOT NULL DEFAULT '',pending_binding TEXT NOT NULL DEFAULT '');
 CREATE TABLE IF NOT EXISTS relay_revocations(controller_seed TEXT NOT NULL,endpoint_id TEXT NOT NULL,endpoint_pin TEXT NOT NULL,address TEXT NOT NULL,name TEXT NOT NULL,created INTEGER NOT NULL,next_attempt INTEGER NOT NULL DEFAULT 0,attempts INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(controller_seed,endpoint_id));
 CREATE INDEX IF NOT EXISTS relay_revocations_due ON relay_revocations(next_attempt,created);
 CREATE TRIGGER IF NOT EXISTS relay_owned_node_revoked BEFORE DELETE ON nodes
 BEGIN INSERT OR IGNORE INTO relay_revocations(controller_seed,endpoint_id,endpoint_pin,address,name,created)
 SELECT r.controller_seed,r.endpoint_id,r.endpoint_pin,r.address,r.name,CAST(strftime('%s','now') AS INTEGER)*1000
 FROM relay_devices r JOIN callback_peers c ON c.name=r.name AND c.digest=r.binding
 WHERE r.name=OLD.name AND r.binding<>'' AND c.assist_until=0;
 END;
 CREATE TRIGGER IF NOT EXISTS relay_owned_pending_revoked BEFORE DELETE ON device_invites WHEN OLD.lifetime='persistent'
 BEGIN INSERT OR IGNORE INTO relay_revocations(controller_seed,endpoint_id,endpoint_pin,address,name,created)
 SELECT controller_seed,next_id,next_pin,address,name,CAST(strftime('%s','now') AS INTEGER)*1000
 FROM relay_devices WHERE name=OLD.name AND binding='' AND next_pin<>'';
 END;
 CREATE TRIGGER IF NOT EXISTS relay_owned_pending_reissued BEFORE UPDATE OF digest ON device_invites WHEN OLD.lifetime='persistent'
 BEGIN INSERT OR IGNORE INTO relay_revocations(controller_seed,endpoint_id,endpoint_pin,address,name,created)
 SELECT controller_seed,next_id,next_pin,address,name,CAST(strftime('%s','now') AS INTEGER)*1000
 FROM relay_devices WHERE name=OLD.name AND binding='' AND next_pin<>'';
 END;
 CREATE TRIGGER IF NOT EXISTS relay_node_deleted AFTER DELETE ON nodes BEGIN DELETE FROM relay_devices WHERE name=OLD.name; END;
 CREATE TRIGGER IF NOT EXISTS relay_invite_reissued AFTER UPDATE OF digest ON device_invites BEGIN DELETE FROM relay_devices WHERE name=OLD.name AND binding=''; END;
 CREATE TRIGGER IF NOT EXISTS relay_invite_deleted AFTER DELETE ON device_invites BEGIN DELETE FROM relay_devices WHERE name=OLD.name AND binding=''; END;
 CREATE TRIGGER IF NOT EXISTS callback_node_deleted AFTER DELETE ON nodes BEGIN DELETE FROM callback_peers WHERE name=OLD.name; END;
 CREATE TABLE IF NOT EXISTS node_sudo(node TEXT PRIMARY KEY, enabled INTEGER NOT NULL DEFAULT 0, updated INTEGER NOT NULL DEFAULT 0);
 CREATE TRIGGER IF NOT EXISTS node_sudo_delete AFTER DELETE ON nodes BEGIN DELETE FROM node_sudo WHERE node=OLD.name; END;
 CREATE TRIGGER IF NOT EXISTS node_sudo_edit AFTER UPDATE OF mode,ssh_target,ssh_port,ssh_identity,ssh_config,url ON nodes
 WHEN OLD.mode<>NEW.mode OR OLD.ssh_target<>NEW.ssh_target OR OLD.ssh_port<>NEW.ssh_port OR OLD.ssh_identity<>NEW.ssh_identity OR OLD.ssh_config<>NEW.ssh_config OR OLD.url<>NEW.url
 BEGIN DELETE FROM node_sudo WHERE node=OLD.name; END;
 CREATE TABLE IF NOT EXISTS audit(id INTEGER PRIMARY KEY, at INTEGER NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL, target TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS capability_bindings(capability TEXT NOT NULL,node TEXT NOT NULL,enabled INTEGER NOT NULL,state TEXT NOT NULL,version TEXT NOT NULL,checked_at INTEGER NOT NULL,PRIMARY KEY(capability,node));
 CREATE TABLE IF NOT EXISTS capability_grants(actor TEXT NOT NULL REFERENCES clients(name) ON DELETE CASCADE,capability TEXT NOT NULL,node TEXT NOT NULL,enabled INTEGER NOT NULL,PRIMARY KEY(actor,capability,node));
 CREATE TABLE IF NOT EXISTS mcp_jobs(id TEXT PRIMARY KEY,actor TEXT NOT NULL,node TEXT NOT NULL,capability TEXT NOT NULL,operation TEXT NOT NULL,revision INTEGER NOT NULL,request_id TEXT NOT NULL,fingerprint TEXT NOT NULL,state TEXT NOT NULL,created INTEGER NOT NULL,updated INTEGER NOT NULL,result BLOB,error TEXT NOT NULL DEFAULT '');
 CREATE UNIQUE INDEX IF NOT EXISTS mcp_jobs_request ON mcp_jobs(actor,request_id) WHERE request_id<>'';
 CREATE TABLE IF NOT EXISTS mcp_servers(id TEXT PRIMARY KEY,name TEXT NOT NULL,command TEXT NOT NULL,args TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS mcp_history(server_id TEXT NOT NULL REFERENCES mcp_servers(id) ON DELETE CASCADE,revision INTEGER NOT NULL,snapshot BLOB NOT NULL,PRIMARY KEY(server_id,revision));
 CREATE TABLE IF NOT EXISTS mcp_oauth(id TEXT PRIMARY KEY REFERENCES mcp_servers(id) ON DELETE CASCADE,revision INTEGER NOT NULL,issuer TEXT NOT NULL,authorization_url TEXT NOT NULL,token_url TEXT NOT NULL,client_id TEXT NOT NULL,scope TEXT NOT NULL,resource TEXT NOT NULL,redirect TEXT NOT NULL,state_hash TEXT NOT NULL DEFAULT '',verifier TEXT NOT NULL DEFAULT '',deadline INTEGER NOT NULL DEFAULT 0,access TEXT NOT NULL DEFAULT '',refresh TEXT NOT NULL DEFAULT '',expires INTEGER NOT NULL DEFAULT 0,generation INTEGER NOT NULL DEFAULT 0,require_issuer INTEGER NOT NULL DEFAULT 0);
 CREATE UNIQUE INDEX IF NOT EXISTS mcp_oauth_state ON mcp_oauth(state_hash) WHERE state_hash<>'';
 CREATE TABLE IF NOT EXISTS compatibility_reports(actor TEXT NOT NULL REFERENCES clients(name) ON DELETE CASCADE,kind TEXT NOT NULL,state TEXT NOT NULL,note TEXT NOT NULL,at INTEGER NOT NULL,version TEXT NOT NULL,PRIMARY KEY(actor,kind));
 CREATE TRIGGER IF NOT EXISTS capability_node_deleted AFTER DELETE ON nodes BEGIN DELETE FROM capability_bindings WHERE node=OLD.name; DELETE FROM capability_grants WHERE node=OLD.name; END;
 CREATE TRIGGER IF NOT EXISTS capability_client_revoked AFTER UPDATE OF revoked ON clients WHEN NEW.revoked=1 BEGIN DELETE FROM capability_grants WHERE actor=NEW.name; END;
 INSERT OR IGNORE INTO capability_bindings VALUES('cua-driver','local',1,'unknown','',0);
 INSERT OR IGNORE INTO capability_bindings VALUES('agent-browser','local',1,'unknown','',0);
 CREATE TABLE IF NOT EXISTS skill_entries(id TEXT PRIMARY KEY,uri TEXT UNIQUE NOT NULL,manifest TEXT NOT NULL,enabled INTEGER NOT NULL,builtin INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS skill_history(skill_id TEXT NOT NULL REFERENCES skill_entries(id) ON DELETE CASCADE,revision INTEGER NOT NULL,manifest TEXT NOT NULL,source_meta TEXT NOT NULL,payload BLOB NOT NULL,archived_at INTEGER NOT NULL,PRIMARY KEY(skill_id,revision));
 CREATE TABLE IF NOT EXISTS skill_files(skill_id TEXT NOT NULL REFERENCES skill_entries(id) ON DELETE CASCADE,uri TEXT PRIMARY KEY,mime TEXT NOT NULL,data BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS skill_grants(skill_id TEXT NOT NULL REFERENCES skill_entries(id) ON DELETE CASCADE,actor TEXT NOT NULL REFERENCES clients(name) ON DELETE CASCADE,PRIMARY KEY(skill_id,actor));
 CREATE TRIGGER IF NOT EXISTS skill_client_revoked AFTER UPDATE OF revoked ON clients WHEN NEW.revoked=1 BEGIN DELETE FROM skill_grants WHERE actor=NEW.name; END;
 DROP TABLE IF EXISTS snippets;`)
	if err != nil {
		db.Close()
		return nil, err
	}
	ensureColumn(db, "device_invites", "lifetime TEXT NOT NULL DEFAULT 'persistent'")
	ensureColumn(db, "device_invites", "duration_sec INTEGER NOT NULL DEFAULT 0")
	ensureColumn(db, "callback_peers", "lifetime TEXT NOT NULL DEFAULT 'persistent'")
	ensureColumn(db, "callback_peers", "assist_until INTEGER NOT NULL DEFAULT 0")
	ensureColumn(db, "callback_peers", "duration_sec INTEGER NOT NULL DEFAULT 0")
	ensureColumn(db, "callback_peers", "last_seen INTEGER NOT NULL DEFAULT 0")
	ensureColumn(db, "mcp_servers", "transport TEXT NOT NULL DEFAULT 'stdio'")
	ensureColumn(db, "mcp_servers", "endpoint TEXT NOT NULL DEFAULT ''")
	ensureColumn(db, "mcp_servers", "bearer TEXT NOT NULL DEFAULT ''")
	ensureColumn(db, "mcp_servers", "node TEXT NOT NULL DEFAULT 'local'")
	ensureColumn(db, "mcp_servers", "cwd TEXT NOT NULL DEFAULT ''")
	ensureColumn(db, "mcp_servers", "env TEXT NOT NULL DEFAULT '{}'")
	ensureColumn(db, "mcp_servers", "revision INTEGER NOT NULL DEFAULT 1")
	ensureColumn(db, "skill_entries", "revision INTEGER NOT NULL DEFAULT 1")
	for _, table := range []string{"mcp_servers", "skill_entries"} {
		ensureColumn(db, table, "source_key TEXT NOT NULL DEFAULT ''")
		ensureColumn(db, table, "source_meta TEXT NOT NULL DEFAULT ''")
		if _, err = db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS " + table + "_source_unique ON " + table + "(source_key) WHERE source_key<>''"); err != nil {
			db.Close()
			return nil, err
		}
	}
	if _, err = db.Exec("CREATE TRIGGER IF NOT EXISTS mcp_node_deleted AFTER DELETE ON nodes BEGIN DELETE FROM mcp_servers WHERE node=OLD.name; END;"); err != nil {
		db.Close()
		return nil, err
	}

	ensureColumn(db, "jobs", "mode TEXT NOT NULL DEFAULT 'exec'")
	ensureColumn(db, "jobs", "persistent INTEGER NOT NULL DEFAULT 0")
	ensureColumn(db, "jobs", "pid INTEGER NOT NULL DEFAULT 0")
	ensureColumn(db, "jobs", "cwd TEXT NOT NULL DEFAULT ''")
	ensureColumn(db, "jobs", "last_exit INTEGER")
	ensureColumn(db, "jobs", "cmd_seq INTEGER NOT NULL DEFAULT 0")
	ensureColumn(db, "jobs", "signal TEXT NOT NULL DEFAULT ''")
	ensureColumn(db, "jobs", "cols INTEGER NOT NULL DEFAULT 120")
	ensureColumn(db, "jobs", "rows INTEGER NOT NULL DEFAULT 36")
	ensureColumn(db, "jobs", "node TEXT NOT NULL DEFAULT 'local'")
	ensureColumn(db, "jobs", "request_id TEXT NOT NULL DEFAULT ''")
	ensureColumn(db, "nodes", "ssh_identity TEXT NOT NULL DEFAULT ''")
	ensureColumn(db, "nodes", "ssh_config TEXT NOT NULL DEFAULT ''")
	ensureColumn(db, "topology_cache", "observed_at INTEGER NOT NULL DEFAULT 0")
	ensureColumn(db, "nodes", "default_cwd TEXT NOT NULL DEFAULT '~'")
	ensureColumn(db, "client_grants", "confirm_before_exec INTEGER NOT NULL DEFAULT 0")

	if _, err = db.Exec(`CREATE TRIGGER IF NOT EXISTS node_identity_changed AFTER UPDATE OF mode,url,ssh_target,ssh_port,ssh_identity,ssh_config,remote_port ON nodes
 WHEN OLD.mode<>NEW.mode OR OLD.url<>NEW.url OR OLD.ssh_target<>NEW.ssh_target OR OLD.ssh_port<>NEW.ssh_port OR OLD.ssh_identity<>NEW.ssh_identity OR OLD.ssh_config<>NEW.ssh_config OR OLD.remote_port<>NEW.remote_port
 BEGIN UPDATE node_identity SET id=lower(hex(randomblob(16))) WHERE name=NEW.name;
 DELETE FROM topology_cache WHERE gateway=NEW.name;
 DELETE FROM child_grant_identity WHERE substr(route,1,length(NEW.name)+1)=NEW.name||'/';
 UPDATE client_grants SET allowed_nodes=(SELECT json_group_array(value) FROM json_each(allowed_nodes) WHERE value<>NEW.name AND substr(value,1,length(NEW.name)+1)<>NEW.name||'/') WHERE EXISTS(SELECT 1 FROM json_each(allowed_nodes) WHERE value=NEW.name OR substr(value,1,length(NEW.name)+1)=NEW.name||'/'); END;`); err != nil {
		db.Close()
		return nil, err
	}

	_, _ = db.Exec("INSERT OR IGNORE INTO workspaces(name,root,shell,programs) VALUES(?,?,1,'[]')", InternalSSHWorkspace, "/")

	if err = os.Chmod(dbPath, 0600); err != nil {
		db.Close()
		return nil, err
	}
	if err = s.ensureBuiltinSkill(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// OpenWorker opens an existing initialized Store directory for a job supervisor subprocess
// without re-running schema DDL / ALTER TABLE write locks on magterm.db.
func OpenWorker(dir string) (*Store, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dir, "magterm.db")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &Store{
		DB:     db,
		Dir:    dir,
		Mux:    NewSSHControlPool(dir),
		Broker: NewStreamBroker(),
	}, nil
}

func (s *Store) Close() error {
	s.MCPJobRuntime.Close()
	s.CapabilityRuntime.Close()
	if s.SSH != nil {
		s.SSH.CloseAll()
	}
	if s.Mux != nil && s.ownsMux {
		s.Mux.CloseAll()
	}
	return s.DB.Close()
}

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
	if admin != "" && subtle.ConstantTimeCompare([]byte(token), []byte(admin)) == 1 {
		return Principal{
			Name:   "local-admin",
			Admin:  true,
			Grants: ClientGrants{AllowPTY: true, AllowedNodes: []string{"*"}, AllowRemoteIngress: false},
		}, nil
	}
	var p Principal
	var rawNodes string
	err := s.DB.QueryRow(`SELECT c.name, c.workspace,
		COALESCE(g.allow_pty, 1),
		COALESCE(g.allowed_nodes, '["local"]'),
		COALESCE(g.allow_remote_ingress, 0),
		COALESCE(g.confirm_before_exec, 0)
		FROM clients c LEFT JOIN client_grants g ON g.name = c.name
		WHERE c.digest=? AND c.revoked=0`, digest(token)).Scan(
		&p.Name, &p.Workspace, &p.Grants.AllowPTY, &rawNodes, &p.Grants.AllowRemoteIngress, &p.Grants.ConfirmBeforeExec,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrDenied
	}
	if err != nil {
		return p, err
	}
	_ = json.Unmarshal([]byte(rawNodes), &p.Grants.AllowedNodes)
	p.Grants = normalizeGrants(p.Grants)
	return p, nil
}

func (s *Store) Audit(actor, action, target string) error {
	_, err := s.DB.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), actor, action, target)
	return err
}

func normalizeWorkspace(w Workspace) (Workspace, error) {
	if !validName.MatchString(w.Name) || w.Name == InternalSSHWorkspace {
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
	clean := make([]string, 0, len(w.Programs))
	seen := map[string]bool{}
	for _, prog := range w.Programs {
		prog = strings.TrimSpace(prog)
		if prog == "" {
			continue
		}
		if filepath.Base(prog) != prog || strings.ContainsAny(prog, "/\\ \t\n") {
			return w, errors.New("程序名称不能包含路径或空白字符")
		}
		if !seen[prog] {
			seen[prog] = true
			clean = append(clean, prog)
		}
	}
	w.Programs = clean
	return w, nil
}

func (s *Store) AddWorkspace(p Principal, w Workspace) (Workspace, error) {
	if !p.Admin {
		return w, ErrDenied
	}
	var err error
	if w, err = normalizeWorkspace(w); err != nil {
		return w, err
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

func (s *Store) UpdateWorkspace(p Principal, name string, w Workspace) (Workspace, error) {
	if !p.Admin {
		return w, ErrDenied
	}
	if _, err := s.Workspace(p, name); err != nil {
		return w, err
	}
	w.Name = name
	var err error
	if w, err = normalizeWorkspace(w); err != nil {
		return w, err
	}
	raw, _ := json.Marshal(w.Programs)
	if _, err = s.DB.Exec("UPDATE workspaces SET root=?,shell=?,programs=? WHERE name=?", w.Root, w.Shell, string(raw), name); err != nil {
		return w, err
	}
	_ = s.Audit(p.Name, "workspace.update", name)
	return w, nil
}

func (s *Store) DeleteWorkspace(p Principal, name string) error {
	if !p.Admin {
		return ErrDenied
	}
	if name == InternalSSHWorkspace {
		return ErrDenied
	}
	var clientCount int
	if err := s.DB.QueryRow("SELECT count(*) FROM clients WHERE workspace=? AND revoked=0", name).Scan(&clientCount); err != nil {
		return err
	}
	if clientCount > 0 {
		return errors.New("仍有未撤销的客户端绑定在此工作区，请先迁移或撤销客户端")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, _ = tx.Exec("UPDATE jobs SET cancel_requested=1 WHERE workspace=? AND state IN ('starting','running')", name)
	_, _ = tx.Exec("DELETE FROM jobs WHERE workspace=? AND state NOT IN ('starting','running')", name)
	res, err := tx.Exec("DELETE FROM workspaces WHERE name=?", name)
	if err != nil {
		return errors.New("该工作区存在运行中任务或关联记录，请先停止任务后再移除")
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	_, _ = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", time.Now().UnixMilli(), p.Name, "workspace.delete", name)
	return tx.Commit()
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
	if name == InternalSSHWorkspace {
		return Workspace{}, ErrNotFound
	}
	if !p.Allows(name) {
		return Workspace{}, ErrDenied
	}
	return scanWorkspace(s.DB.QueryRow("SELECT name,root,shell,programs FROM workspaces WHERE name=?", name))
}

func (s *Store) Workspaces(p Principal) ([]Workspace, error) {
	q := "SELECT name,root,shell,programs FROM workspaces WHERE name!=?"
	args := []any{InternalSSHWorkspace}
	if !p.Admin {
		q += " AND name=?"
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

func saveGrantsTx(tx *sql.Tx, name string, g ClientGrants) error {
	g = normalizeGrants(g)
	rawNodes, _ := json.Marshal(g.AllowedNodes)
	_, err := tx.Exec(
		`INSERT INTO client_grants(name, allow_pty, allowed_nodes, allow_remote_ingress, confirm_before_exec) VALUES(?,?,?,?,?)
		 ON CONFLICT(name) DO UPDATE SET allow_pty=excluded.allow_pty, allowed_nodes=excluded.allowed_nodes, allow_remote_ingress=excluded.allow_remote_ingress, confirm_before_exec=excluded.confirm_before_exec`,
		name, g.AllowPTY, string(rawNodes), g.AllowRemoteIngress, g.ConfirmBeforeExec,
	)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM child_grant_identity WHERE actor=?", name); err != nil {
		return err
	}
	for _, route := range g.AllowedNodes {
		parent, _, ok := strings.Cut(route, "/")
		if !ok {
			continue
		}
		var parentID, childID string
		e := tx.QueryRow(`SELECT ni.id,json_extract(j.value,'$.identity') FROM topology_cache t JOIN node_identity ni ON ni.name=t.gateway JOIN json_each(t.views) j WHERE t.gateway=? AND json_extract(j.value,'$.name')=?`, parent, route).Scan(&parentID, &childID)
		if e != nil || parentID == "" || childID == "" {
			return errors.New("请先刷新设备目录，再授权下属终端：" + route)
		}
		if _, err = tx.Exec("INSERT INTO child_grant_identity(actor,route,parent_id,child_id) VALUES(?,?,?,?)", name, route, parentID, childID); err != nil {
			return err
		}
	}
	return err
}

func (s *Store) NewClient(p Principal, name, workspace string) (string, error) {
	return s.NewClientWithGrants(p, name, workspace, DefaultClientGrants())
}

func (s *Store) NewClientWithGrants(p Principal, name, workspace string, grants ClientGrants) (string, error) {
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
	token = "mt_" + token
	tx, err := s.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	if _, err = tx.Exec("INSERT INTO clients(name,workspace,digest,created) VALUES(?,?,?,?)", name, workspace, digest(token), now); err != nil {
		return "", err
	}
	if err = saveGrantsTx(tx, name, grants); err != nil {
		return "", err
	}
	if _, err = tx.Exec("INSERT INTO audit(at,actor,action,target) VALUES(?,?,?,?)", now, p.Name, "client.create", name); err != nil {
		return "", err
	}
	return token, tx.Commit()
}

func (s *Store) Clients(p Principal) ([]Client, error) {
	if !p.Admin {
		return nil, ErrDenied
	}
	rows, err := s.DB.Query(`SELECT c.name, c.workspace, c.created, c.revoked,
		COALESCE(m.label, c.name),
		COALESCE(g.allow_pty, 1),
		COALESCE(g.allowed_nodes, '["local"]'),
		COALESCE(g.allow_remote_ingress, 0),
		COALESCE(g.confirm_before_exec, 0)
		FROM clients c
		LEFT JOIN client_metadata m ON m.name = c.name
		LEFT JOIN client_grants g ON g.name = c.name
		WHERE COALESCE(m.deleted, 0) = 0
		ORDER BY c.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Client{}
	for rows.Next() {
		var c Client
		var rawNodes string
		if err = rows.Scan(&c.Name, &c.Workspace, &c.Created, &c.Revoked, &c.Label, &c.Grants.AllowPTY, &rawNodes, &c.Grants.AllowRemoteIngress, &c.Grants.ConfirmBeforeExec); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(rawNodes), &c.Grants.AllowedNodes)
		c.Grants = normalizeGrants(c.Grants)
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
	s.CancelMCPJobsFor(name, "")
	return s.RemoveLocalToken(name)
}

const jobCols = "id,node,request_id,actor,spec,mode,persistent,pid,cwd,state,exit_code,last_exit,cmd_seq,signal,cols,rows,error,created,updated,cancel_requested,truncated"

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var j Job
	var raw string
	var code, lastExit sql.NullInt64
	err := row.Scan(
		&j.ID, &j.Node, &j.RequestID, &j.Actor, &raw, &j.Mode, &j.Persistent, &j.PID, &j.Cwd,
		&j.State, &code, &lastExit, &j.CmdSeq, &j.Signal, &j.Cols, &j.Rows,
		&j.Error, &j.Created, &j.Updated, &j.CancelRequested, &j.Truncated,
	)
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
	if lastExit.Valid {
		n := int(lastExit.Int64)
		j.LastExit = &n
	}
	err = json.Unmarshal([]byte(raw), &j.Spec)
	if j.Node == "" {
		j.Node = "local"
	}
	if j.Mode == "" {
		j.Mode = "exec"
	}
	if j.Cwd == "" {
		j.Cwd = j.Spec.Cwd
	}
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
	if !p.AllowsNode(j.Node) || (p.Delegated && j.Actor != p.Name) {
		return Job{}, ErrDenied
	}
	if !p.Admin && !p.Allows(j.Spec.Workspace) {
		return Job{}, ErrNotFound
	}
	return j, nil
}

func (s *Store) Jobs(p Principal) ([]Job, error) {
	return s.JobsByNode(p, "")
}

func (s *Store) JobsByNode(p Principal, nodeFilter string) ([]Job, error) {
	q := "SELECT " + jobCols + " FROM jobs WHERE 1=1"
	var args []any
	if !p.Admin {
		q += " AND workspace=?"
		args = append(args, p.Workspace)
	}
	if p.Delegated {
		q += " AND actor=?"
		args = append(args, p.Name)
	}
	nodeFilter = strings.TrimSpace(nodeFilter)
	if nodeFilter != "" && nodeFilter != "*" {
		q += " AND node=?"
		args = append(args, nodeFilter)
	}
	rows, err := s.DB.Query(q+" ORDER BY (state IN ('starting','running')) DESC, persistent DESC, created DESC LIMIT 200", args...)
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
		if p.AllowsNode(j.Node) {
			out = append(out, j)
		}
	}
	return out, rows.Err()
}

func (s *Store) Sessions(p Principal) ([]Job, error) {
	return s.SessionsByNode(p, "")
}

func (s *Store) SessionsByNode(p Principal, nodeFilter string) ([]Job, error) {
	q := "SELECT " + jobCols + " FROM jobs WHERE persistent=1 AND state IN ('starting','running')"
	var args []any
	if !p.Admin {
		q += " AND workspace=?"
		args = append(args, p.Workspace)
	}
	if p.Delegated {
		q += " AND actor=?"
		args = append(args, p.Name)
	}
	nodeFilter = strings.TrimSpace(nodeFilter)
	if nodeFilter != "" && nodeFilter != "*" {
		q += " AND node=?"
		args = append(args, nodeFilter)
	}
	rows, err := s.DB.Query(q+" ORDER BY created DESC", args...)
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
		if p.AllowsNode(j.Node) {
			out = append(out, j)
		}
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
	if s.Broker != nil {
		s.Broker.Publish(id)
	}
	return s.Job(p, id)
}

func (s *Store) Sweep() error {
	now := time.Now().UnixMilli()
	_, err := s.DB.Exec("UPDATE jobs SET state='lost',error='Supervisor heartbeat expired; process outcome unknown',updated=? WHERE state IN ('starting','running') AND updated<?", now, now-30000)
	if err != nil {
		return err
	}
	if _, err = s.DB.Exec("DELETE FROM device_invites WHERE expires<=?", now); err != nil {
		return err
	}
	if err = s.SweepAssistance(now); err != nil {
		return err
	}
	return s.pruneLocalSessions(now)
}

func (s *Store) FrameLogPath(id string) string  { return filepath.Join(s.Dir, "logs", id+".iop") }
func (s *Store) LegacyLogPath(id string) string { return filepath.Join(s.Dir, "logs", id+".log") }
func (s *Store) SocketPath(id string) string    { return filepath.Join(s.Dir, "run", id+".sock") }

type StreamChunk struct {
	Job          Job    `json:"job"`
	Stdout       string `json:"stdout,omitempty"`
	Stderr       string `json:"stderr,omitempty"`
	Text         string `json:"text,omitempty"`
	StdoutBase64 string `json:"stdout_base64,omitempty"`
	StderrBase64 string `json:"stderr_base64,omitempty"`
	StdoutBytes  int    `json:"stdout_bytes"`
	StderrBytes  int    `json:"stderr_bytes"`
	Cursor       int64  `json:"cursor"`
	NextCursor   int64  `json:"next_cursor"`
	Offset       int64  `json:"offset"`
	More         bool   `json:"more"`
}

func (s *Store) ReadJobStream(p Principal, id string, cursor int64, maxBytes int, streamFilter string) (Job, StreamSlice, error) {
	j, err := s.Job(p, id)
	if err != nil {
		return Job{}, StreamSlice{}, err
	}
	fp := s.FrameLogPath(id)
	if _, statErr := os.Stat(fp); statErr == nil {
		sl, e := readFramedFile(fp, cursor, maxBytes, streamFilter)
		return j, sl, e
	}
	lp := s.LegacyLogPath(id)
	f, err := os.Open(lp)
	if errors.Is(err, os.ErrNotExist) {
		return j, StreamSlice{}, nil
	}
	if err != nil {
		return j, StreamSlice{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return j, StreamSlice{}, err
	}
	size := st.Size()
	if maxBytes <= 0 {
		maxBytes = 65536
	}
	if cursor < 0 {
		cursor = max(0, size-int64(maxBytes))
	}
	if cursor > size {
		cursor = size
	}
	buf := make([]byte, min(int64(maxBytes), size-cursor))
	n, _ := f.ReadAt(buf, cursor)
	raw := buf[:n]
	return j, StreamSlice{
		Stdout:     raw,
		Merged:     raw,
		Cursor:     cursor,
		NextCursor: cursor + int64(n),
		TotalSize:  size,
		More:       cursor+int64(n) < size,
	}, nil
}

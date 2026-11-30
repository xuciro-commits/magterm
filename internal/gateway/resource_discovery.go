package gateway

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"magterm/internal/engine"
)

// Discovery is a user-initiated admin operation, not a background crawler.
// Every import repeats discovery and verifies the selected content fingerprint.
type resourceScope struct {
	Scope     string `json:"scope"`
	Node      string `json:"node,omitempty"`
	Workspace string `json:"workspace,omitempty"`
}
type resourceCandidate struct {
	Origin    engine.ResourceOrigin  `json:"origin"`
	Kind      string                 `json:"kind"`
	Name      string                 `json:"name"`
	Summary   string                 `json:"summary"`
	State     string                 `json:"state"`
	Message   string                 `json:"message,omitempty"`
	Existing  string                 `json:"existing,omitempty"`
	Revision  int64                  `json:"revision,omitempty"`
	CanUpdate bool                   `json:"can_update,omitempty"`
	Files     []engine.SkillResource `json:"files,omitempty"`
	mcp       *engine.MCPServer
	skill     *engine.SkillImport
	program   string
}
type discoveryResult struct {
	Candidates []resourceCandidate `json:"candidates"`
	Warnings   []string            `json:"warnings"`
}
type resourceFS interface {
	Read(string, int64) ([]byte, error)
	Dirs(string) ([]string, error)
	Skill(string) (engine.SkillImport, error)
	Program(string) (string, error)
}

const resourceFileLimit = 1 << 20
const discoveryLimit = 100

var errMissingResource = os.ErrNotExist

func resourceHash(v any) string {
	b, _ := json.Marshal(v)
	return fmt.Sprintf("sha256:%x", sha256.Sum256(b))
}
func candidate(scope resourceScope, node, kind, p, name string, v any) resourceCandidate {
	origin := engine.ResourceOrigin{Scope: scope.Scope, Node: node, Path: p, Name: name, Digest: resourceHash(v)}
	origin.Key = strings.TrimPrefix(resourceHash([]string{node, kind, p, name}), "sha256:")
	return resourceCandidate{Origin: origin, Kind: kind, Name: name, State: "ready"}
}

type localResourceFS struct {
	root *os.Root
	base string
}

func readBounded(r io.Reader, n int64) ([]byte, error) {
	b, e := io.ReadAll(io.LimitReader(r, n+1))
	if e == nil && int64(len(b)) > n {
		e = errors.New("resource exceeds size limit")
	}
	return b, e
}
func (f localResourceFS) Read(p string, n int64) ([]byte, error) {
	st, e := f.root.Lstat(p)
	if e != nil {
		return nil, e
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular resource file")
	}
	h, e := f.root.Open(p)
	if e != nil {
		return nil, e
	}
	defer h.Close()
	st, e = h.Stat()
	if e != nil || !st.Mode().IsRegular() {
		return nil, errors.New("resource changed")
	}
	return readBounded(h, n)
}
func (f localResourceFS) Dirs(p string) ([]string, error) {
	h, e := f.root.Open(p)
	if e != nil {
		return nil, e
	}
	defer h.Close()
	entries, e := h.ReadDir(discoveryLimit + 1)
	if e != nil && e != io.EOF {
		return nil, e
	}
	if len(entries) > discoveryLimit {
		return nil, errors.New("too many entries; choose a narrower scope")
	}
	var out []string
	for _, x := range entries {
		if x.IsDir() && !strings.HasPrefix(x.Name(), ".") {
			out = append(out, x.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}
func (f localResourceFS) Skill(p string) (engine.SkillImport, error) {
	in := engine.SkillImport{Folder: path.Base(p), Files: map[string][]byte{}}
	var total int
	var walk func(string, int) error
	walk = func(dir string, depth int) error {
		if depth > 12 {
			return errors.New("skill directory too deep")
		}
		h, e := f.root.Open(dir)
		if e != nil {
			return e
		}
		defer h.Close()
		entries, e := h.ReadDir(513)
		if e != nil && e != io.EOF {
			return e
		}
		if len(entries) > 512 {
			return errors.New("too many skill files")
		}
		for _, x := range entries {
			if strings.HasPrefix(x.Name(), ".") {
				continue
			}
			next := path.Join(dir, x.Name())
			if x.IsDir() {
				if e = walk(next, depth+1); e != nil {
					return e
				}
				continue
			}
			if !x.Type().IsRegular() {
				return errors.New("skill contains non-regular file")
			}
			if len(in.Files) >= 512 {
				return errors.New("too many skill files")
			}
			data, e := f.Read(next, 4<<20)
			if e != nil {
				return e
			}
			total += len(data)
			if total > 16<<20 {
				return errors.New("skill exceeds size limit")
			}
			in.Files[strings.TrimPrefix(next, p+"/")] = data
		}
		return nil
	}
	return in, walk(p, 0)
}
func (f localResourceFS) Program(name string) (string, error) {
	// Resolve only names from the existing catalog or a configured workspace.
	for _, e := range engine.LoginEnv() {
		if strings.HasPrefix(e, "PATH=") {
			for _, d := range filepath.SplitList(strings.TrimPrefix(e, "PATH=")) {
				if !filepath.IsAbs(d) {
					continue
				}
				p := filepath.Join(d, name)
				st, e := os.Stat(p)
				if e == nil && st.Mode().IsRegular() && st.Mode().Perm()&0111 != 0 {
					return p, nil
				}
			}
		}
	}
	return "", errMissingResource
}

type remoteResourceFS struct {
	ctx   context.Context
	store *engine.Store
	node  engine.Node
	root  string
}
type capBuffer struct {
	bytes.Buffer
	limit int64
}

func (b *capBuffer) Write(p []byte) (int, error) {
	if int64(b.Len()+len(p)) > b.limit {
		return 0, errors.New("resource output exceeds limit")
	}
	return b.Buffer.Write(p)
}
func (f remoteResourceFS) run(script string, limit int64, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(f.ctx, 8*time.Second)
	defer cancel()
	argv := append([]string{"-c", script, "sh", f.root}, args...)
	cmd, e := f.store.MCPCommand(f.node, "/bin/sh", argv)
	if e != nil {
		return nil, e
	}
	b := &capBuffer{limit: limit}
	cmd.Stdout = b
	cmd.Stderr = io.Discard
	if e = cmd.Start(); e != nil {
		return nil, e
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case e = <-done:
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-done
		return nil, ctx.Err()
	}
	if e != nil {
		var ex *exec.ExitError
		if errors.As(e, &ex) && ex.ExitCode() == 44 {
			return nil, errMissingResource
		}
		return nil, fmt.Errorf("remote resource read failed: %w", e)
	}
	return b.Bytes(), nil
}

// Only fixed read-only scripts, with paths passed as positional arguments.
// Resolve each relative component without following symbolic links.
const remoteRootScript = `case "$1" in "~") root="$HOME";; "~/"*) root="$HOME/${1#\~/}";; /*) root="$1";; *) exit 45;; esac
cd "$root" || exit 45
root=$(pwd -P) || exit 45
safe() {
 case "$1" in ""|/*|../*|*/../*|*/..|..) return 1;; esac
 rest="$1"; here="$root"
 while [ -n "$rest" ]; do
  part=${rest%%/*}; [ -n "$part" ] || return 1
  here="$here/$part"; [ ! -L "$here" ] || return 1
  case "$rest" in */*) rest=${rest#*/};; *) rest="";; esac
 done
 [ -e "$here" ] || return 44
 return 0
}
`

func (f remoteResourceFS) Read(p string, n int64) ([]byte, error) {
	return f.run(remoteRootScript+`safe "$2" || exit $?; [ -f "$here" ] || exit 45; head -c "$3" "$here"`, n, p, fmt.Sprint(n+1))
}
func (f remoteResourceFS) Dirs(p string) ([]string, error) {
	b, e := f.run(remoteRootScript+`safe "$2" || exit $?; [ -d "$here" ] || exit 45; for d in "$here"/*; do [ -d "$d" ] && [ ! -L "$d" ] || continue; printf '%s\000' "${d##*/}"; done`, 64<<10, p)
	if e != nil {
		return nil, e
	}
	var out []string
	for _, n := range strings.Split(string(b), "\x00") {
		if n != "" && !strings.ContainsAny(n, "/\\\r\n") && !strings.HasPrefix(n, ".") {
			out = append(out, n)
		}
	}
	if len(out) > discoveryLimit {
		return nil, errors.New("too many entries")
	}
	sort.Strings(out)
	return out, nil
}
func (f remoteResourceFS) Skill(p string) (engine.SkillImport, error) {
	in := engine.SkillImport{Folder: path.Base(p), Files: map[string][]byte{}}
	// Archive is never extracted to disk; validate type/path/size before ingesting.
	b, e := f.run(remoteRootScript+`safe "$2" || exit $?; [ -d "$here" ] || exit 45; cd "$here" || exit 45; tar -cf - .`, 20<<20, p)
	if e != nil {
		return in, e
	}
	tr := tar.NewReader(bytes.NewReader(b))
	total := 0
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return in, e
		}
		n := strings.TrimPrefix(h.Name, "./")
		if n == "." || n == "" {
			continue
		}
		hidden := false
		for _, s := range strings.Split(strings.TrimSuffix(n, "/"), "/") {
			if strings.HasPrefix(s, ".") {
				hidden = true
			}
		}
		if hidden {
			continue
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg || path.Clean(n) != n || strings.HasPrefix(n, "/") || strings.HasPrefix(n, "../") || h.Size > 4<<20 || len(in.Files) >= 512 {
			return in, errors.New("unsafe skill archive")
		}
		if _, ok := in.Files[n]; ok {
			return in, errors.New("duplicate skill file")
		}
		data, e := readBounded(tr, 4<<20)
		if e != nil {
			return in, e
		}
		total += len(data)
		if total > 16<<20 {
			return in, errors.New("skill exceeds size limit")
		}
		in.Files[n] = data
	}
	return in, nil
}
func (f remoteResourceFS) Program(name string) (string, error) {
	b, e := f.run(`p=$(command -v "$2") || exit 44; case "$p" in /*) printf '%s' "$p";; *) exit 44;; esac`, 4096, name)
	return string(b), e
}

type discoverySource struct {
	config string
	key    string
	skills []string
	toml   bool
}

func discoverySources(scope string) []discoverySource {
	switch scope {
	case "claude":
		return []discoverySource{{".claude.json", "mcpServers", []string{".claude/skills"}, false}, {"Library/Application Support/Claude/claude_desktop_config.json", "mcpServers", nil, false}}
	case "codex":
		return []discoverySource{{".codex/config.toml", "", []string{".codex/skills", ".agents/skills"}, true}}
	case "gemini":
		return []discoverySource{{".gemini/settings.json", "mcpServers", []string{".gemini/skills"}, false}}
	case "cursor":
		return []discoverySource{{".cursor/mcp.json", "mcpServers", []string{".cursor/skills"}, false}}
	case "vscode":
		return []discoverySource{{"Library/Application Support/Code/User/mcp.json", "servers", nil, false}, {".config/Code/User/mcp.json", "servers", nil, false}}
	case "project":
		return []discoverySource{{".mcp.json", "mcpServers", []string{".claude/skills", ".agents/skills", "skills"}, false}, {".cursor/mcp.json", "mcpServers", []string{".cursor/skills"}, false}, {".vscode/mcp.json", "servers", nil, false}, {".codex/config.toml", "", []string{".codex/skills"}, true}, {".gemini/settings.json", "mcpServers", []string{".gemini/skills"}, false}}
	case "terminal":
		return []discoverySource{{"", "", []string{".agents/skills", "skills"}, false}}
	}
	return nil
}
func knownScope(s string) bool { return len(discoverySources(s)) > 0 }
func parseJSONServers(raw []byte, key string) (map[string]json.RawMessage, error) {
	var root map[string]json.RawMessage
	if e := json.Unmarshal(raw, &root); e != nil {
		return nil, e
	}
	var servers map[string]json.RawMessage
	if b, ok := root[key]; ok {
		if e := json.Unmarshal(b, &servers); e != nil {
			return nil, e
		}
	}
	return servers, nil
}

// Common Codex TOML scalar/array subset; unsupported options are surfaced as
// blocked candidates rather than silently dropped or interpreted as JSON.
func parseCodexServers(raw []byte) (map[string]json.RawMessage, error) {
	out := map[string]map[string]any{}
	current := ""
	section := ""
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			current = ""
			section = ""
			if strings.HasPrefix(line, "[mcp_servers.") && strings.HasSuffix(line, "]") {
				name := strings.TrimSuffix(strings.TrimPrefix(line, "[mcp_servers."), "]")
				if strings.Contains(name, ".") {
					base, sub, _ := strings.Cut(name, ".")
					base = strings.Trim(base, string(rune(34)))
					if out[base] == nil {
						out[base] = map[string]any{}
					}
					if sub == "env" {
						current = base
						section = "env"
						if _, ok := out[base]["env"]; !ok {
							out[base]["env"] = map[string]any{}
						}
						if _, ok := out[base]["env"].(map[string]any); !ok {
							out[base]["unsupported_syntax"] = true
							current = ""
						}
					} else {
						out[base]["unsupported_section"] = true
					}
					continue
				}
				current = strings.Trim(name, "\"")
				if current == "" {
					continue
				}
				if out[current] == nil {
					out[current] = map[string]any{}
				}
			}
			continue
		}
		if current == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			out[current]["unsupported_syntax"] = true
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		var value any
		if e := json.Unmarshal([]byte(v), &value); e != nil {
			out[current]["unsupported_syntax"] = true
			continue
		}
		if section == "env" {
			m := out[current]["env"].(map[string]any)
			if _, exists := m[k]; exists {
				out[current]["unsupported_syntax"] = true
			}
			m[k] = value
		} else {
			if _, exists := out[current][k]; exists {
				out[current]["unsupported_syntax"] = true
			}
			out[current][k] = value
		}
	}
	result := map[string]json.RawMessage{}
	for name, v := range out {
		b, _ := json.Marshal(v)
		result[name] = b
	}
	return result, nil
}
func mcpCandidate(scope resourceScope, node, src, name string, raw json.RawMessage, project bool, roots ...string) resourceCandidate {
	c := candidate(scope, node, "mcp", src, name, json.RawMessage(raw))
	c.Summary = "MCP 配置"
	if name == "magterm" || name == "quickrun" {
		c.State = "blocked"
		c.Message = "不导入网关自身接入配置"
		return c
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		c.State = "blocked"
		c.Message = "无效 MCP 配置"
		return c
	}
	allowed := map[string]bool{"command": true, "args": true, "url": true, "type": true, "transport": true, "disabled": true, "enabled": true, "env": true, "cwd": true}
	for k := range fields {
		if !allowed[k] {
			c.State = "blocked"
			c.Message = "包含当前运行时尚未支持的配置（如宿主专用鉴权或未知字段）"
			return c
		}
	}
	var conf struct {
		Command   string
		Args      []string
		URL       string
		Type      string
		Transport string
		Cwd       string
		Env       map[string]string
	}
	if json.Unmarshal(raw, &conf) != nil {
		c.State = "blocked"
		c.Message = "配置格式不支持"
		return c
	}
	for _, mode := range []string{conf.Type, conf.Transport} {
		if mode != "" && mode != "stdio" && mode != "http" && mode != "streamable-http" && mode != "streamable_http" {
			c.State = "blocked"
			c.Message = "未知或不支持的传输"
			return c
		}
	}
	v := engine.MCPServer{Name: name, Node: node, Transport: "stdio", Command: conf.Command, Args: conf.Args, Cwd: conf.Cwd, Env: conf.Env}
	if conf.URL != "" {
		u, e := url.Parse(conf.URL)
		if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") || conf.Command != "" || len(conf.Args) > 0 || conf.Cwd != "" || len(conf.Env) > 0 || conf.Type == "stdio" || conf.Transport == "stdio" {
			c.State = "blocked"
			c.Message = "不支持的 HTTP 配置或含凭据地址"
			return c
		}
		v.Transport = "http"
		v.Node = "local"
		v.Command = ""
		v.Args = nil
		v.Endpoint = conf.URL
		if node != "local" {
			c.State = "blocked"
			c.Message = "远端 HTTP 资源需确认网关可达地址后手动添加"
			return c
		}
		c.Summary = "HTTP · " + u.Host
	} else {
		if conf.Command == "" || strings.ContainsAny(conf.Command, "\x00\r\n") || strings.Contains(conf.Command, "${") || (conf.Type != "" && conf.Type != "stdio") || (conf.Transport != "" && conf.Transport != "stdio") {
			c.State = "blocked"
			c.Message = "启动命令或传输不支持"
			return c
		}
		root := ""
		if len(roots) > 0 {
			root = roots[0]
		}
		if strings.Contains(conf.Cwd, "${") || strings.ContainsAny(conf.Cwd, "\x00\r\n") {
			c.State = "blocked"
			c.Message = "工作目录包含宿主变量或无效字符"
			return c
		}
		if project {
			if !path.IsAbs(root) {
				c.State = "blocked"
				c.Message = "项目根目录尚未解析为绝对路径"
				return c
			}
			if v.Cwd == "" {
				v.Cwd = root
			} else if !path.IsAbs(v.Cwd) {
				v.Cwd = path.Join(root, v.Cwd)
			}
			root = path.Clean(root)
			v.Cwd = path.Clean(v.Cwd)
			rel := strings.TrimPrefix(v.Cwd, strings.TrimSuffix(root, "/")+"/")
			if v.Cwd != root && rel == v.Cwd {
				c.State = "blocked"
				c.Message = "项目工作目录超出所选范围，请手动配置"
				return c
			}
		} else if v.Cwd != "" && !path.IsAbs(v.Cwd) {
			c.State = "blocked"
			c.Message = "宿主相对工作目录无法安全确定"
			return c
		}
		for _, value := range v.Env {
			if strings.Contains(value, "${") {
				c.State = "blocked"
				c.Message = "环境变量包含宿主变量引用，请手动配置"
				return c
			}
		}
		if strings.Contains(v.Command, "/") && !path.IsAbs(v.Command) && v.Cwd == "" {
			c.State = "blocked"
			c.Message = "相对命令需要明确工作目录"
			return c
		}
		for _, a := range conf.Args {
			if strings.Contains(a, "${") {
				c.State = "blocked"
				c.Message = "包含宿主变量引用，需手动配置"
				return c
			}
		}
		if node != "local" {
			v.Transport = "ssh"
		}
		c.Summary = v.Transport + " · " + path.Base(v.Command) + fmt.Sprintf(" · %d 个参数", len(v.Args))
		if v.Cwd != "" {
			c.Summary += " · 工作目录 " + v.Cwd
		}
		if len(v.Env) > 0 {
			c.Summary += fmt.Sprintf(" · %d 个环境变量（值不展示）", len(v.Env))
		}
		// Validate local executable and directory existence without executing it.
		if node == "local" && v.Cwd != "" {
			if project {
				actualRoot, err := filepath.EvalSymlinks(root)
				actualCwd, cwdErr := filepath.EvalSymlinks(v.Cwd)
				if err != nil || cwdErr != nil || actualCwd != actualRoot && !strings.HasPrefix(actualCwd, strings.TrimSuffix(actualRoot, "/")+"/") {
					c.State = "blocked"
					c.Message = "工作目录实际位置超出所选范围或不可用"
					return c
				}
			}
			if st, e := os.Stat(v.Cwd); e != nil || !st.IsDir() {
				c.State = "blocked"
				c.Message = "工作目录不存在"
				return c
			}
			if strings.Contains(v.Command, "/") && !path.IsAbs(v.Command) {
				p := path.Join(v.Cwd, v.Command)
				if st, e := os.Stat(p); e != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
					c.State = "blocked"
					c.Message = "相对启动程序不存在或不可执行"
					return c
				}
			}
		}
	}
	if v.Cwd != "" || len(v.Env) > 0 {
		c.Origin.Digest = resourceHash(v)
	}
	c.mcp = &v
	return c
}
func scanResources(ctx context.Context, s Server, req resourceScope) (discoveryResult, error) {
	out := discoveryResult{Candidates: []resourceCandidate{}, Warnings: []string{}}
	if !knownScope(req.Scope) {
		return out, errors.New("unknown resource scope")
	}
	if req.Node == "" {
		req.Node = "local"
	}
	if req.Scope != "project" && req.Workspace != "" {
		return out, errors.New("workspace only valid for project scope")
	}
	var fs resourceFS
	var root string
	var programs []string
	var snapshotBytes int
	if req.Node == "local" {
		if req.Scope == "project" {
			w, e := s.Store.Workspace(engine.Admin, req.Workspace)
			if e != nil {
				return out, e
			}
			root = w.Root
			programs = w.Programs
		} else {
			root = s.wiringHome()
			if root == "" {
				return out, errors.New("local discovery root unavailable")
			}
		}
		r, e := os.OpenRoot(root)
		if e != nil {
			return out, e
		}
		defer r.Close()
		fs = localResourceFS{root: r, base: root}
	} else {
		n, e := s.Store.Node(req.Node)
		if e != nil {
			return out, e
		}
		if !n.IsNativeSSH() {
			return out, errors.New("only native SSH discovery is supported")
		}
		if req.Scope == "project" {
			if req.Workspace != "remote" {
				return out, errors.New("select remote workspace")
			}
			root = n.DefaultCwd
			if root == "" {
				root = "~"
			}
		} else {
			root = "~"
		}
		fs = remoteResourceFS{ctx: ctx, store: s.Store, node: n, root: root}
	}
	add := func(c resourceCandidate) {
		if len(out.Candidates) < discoveryLimit {
			out.Candidates = append(out.Candidates, c)
		}
	}
	warn := func(p string, e error) {
		if !errors.Is(e, errMissingResource) {
			out.Warnings = append(out.Warnings, p+": "+e.Error())
		}
	}
	seen := map[string]bool{}
	for _, src := range discoverySources(req.Scope) {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if src.config != "" {
			b, e := fs.Read(src.config, resourceFileLimit)
			if e != nil {
				warn(src.config, e)
			} else {
				var servers map[string]json.RawMessage
				if src.toml {
					servers, e = parseCodexServers(b)
				} else {
					servers, e = parseJSONServers(b, src.key)
				}
				if e != nil {
					warn(src.config, errors.New("无法解析配置"))
				} else {
					names := make([]string, 0, len(servers))
					for n := range servers {
						names = append(names, n)
					}
					sort.Strings(names)
					for _, n := range names {
						if len(out.Candidates) >= discoveryLimit {
							break
						}
						add(mcpCandidate(req, req.Node, path.Join(root, src.config), n, servers[n], req.Scope == "project", root))
					}
				}
			}
		}
		for _, dir := range src.skills {
			if seen[dir] {
				continue
			}
			seen[dir] = true
			dirs, e := fs.Dirs(dir)
			if e != nil {
				warn(dir, e)
				continue
			}
			for _, name := range dirs {
				if ctx.Err() != nil {
					return out, ctx.Err()
				}
				if len(out.Candidates) >= discoveryLimit {
					break
				}
				p := path.Join(dir, name)
				if _, e = fs.Read(path.Join(p, "SKILL.md"), resourceFileLimit); e != nil {
					warn(p, e)
					continue
				}
				if snapshotBytes >= 32<<20 {
					out.Warnings = append(out.Warnings, "技能快照扫描达到总量上限")
					break
				}
				in, e := fs.Skill(p)
				if e != nil {
					warn(p, e)
					continue
				}
				size := 0
				for _, b := range in.Files {
					size += len(b)
				}
				if snapshotBytes+size > 32<<20 {
					out.Warnings = append(out.Warnings, "技能快照扫描达到总量上限")
					break
				}
				snapshotBytes += size
				manifest, e := engine.PreviewSkill(in)
				if e != nil {
					warn(p, e)
					continue
				}
				c := candidate(req, req.Node, "skill", path.Join(root, p), name, in)
				c.Summary = fmt.Sprintf("%d 个文件 · %s", len(in.Files), manifest.Frontmatter["description"])
				c.Files = manifest.Resources
				c.skill = &in
				add(c)
			}
		}
	}
	if req.Scope == "terminal" || req.Scope == "project" {
		for _, d := range capabilityCatalog {
			if d.Kind == "cli" {
				programs = append(programs, d.Program)
			}
		}
		seen := map[string]bool{}
		for _, name := range programs {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			if seen[name] || name == "" || strings.ContainsAny(name, "/\\\x00\r\n") {
				continue
			}
			seen[name] = true
			p, e := fs.Program(name)
			if e != nil {
				warn(name, e)
				continue
			}
			c := candidate(req, req.Node, "program", p, name, p)
			c.State = "available"
			c.Summary = "已安装 · 原地使用，不复制程序"
			c.program = name
			add(c)
		}
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if len(out.Candidates) >= discoveryLimit {
		out.Warnings = append(out.Warnings, "结果已达到上限，请选择更窄的来源")
	}
	mcps, e := s.Store.MCPServers(engine.Admin)
	if e != nil {
		return out, e
	}
	skills, e := s.Store.SkillViews(engine.Admin)
	if e != nil {
		return out, e
	}
	for i := range out.Candidates {
		c := &out.Candidates[i]
		var origin *engine.ResourceOrigin
		if c.Kind == "mcp" {
			for _, x := range mcps {
				if x.Source != nil && x.Source.Key == c.Origin.Key {
					origin = x.Source
					c.Existing = x.ID
					c.Revision = x.Revision
					c.CanUpdate = !x.Enabled && !x.HasBearer && x.OAuthStatus == "" && c.mcp != nil && x.Node == c.mcp.Node
					break
				}
			}
		}
		if c.Kind == "skill" {
			for _, x := range skills {
				if x.Source != nil && x.Source.Key == c.Origin.Key {
					origin = x.Source
					c.Existing = x.ID
					c.Revision = x.Revision
					c.CanUpdate = !x.Enabled && !x.Builtin && c.skill != nil
					break
				}
			}
		}
		if origin != nil && c.State == "ready" {
			c.State = "imported"
			if origin.Digest != c.Origin.Digest {
				c.State = "changed"
				c.Message = "源内容已变化；更新会替换配置或文件并清除分配，默认关闭"
				if !c.CanUpdate {
					c.Message += "。请先停用资源、清除 HTTP 凭据或检查终端范围"
				}
			}
		}
	}
	return out, nil
}

type selectedResource struct {
	Key      string `json:"key"`
	Digest   string `json:"digest"`
	Revision int64  `json:"revision,omitempty"`
	Update   bool   `json:"update,omitempty"`
}

func (s Server) registerResourceDiscovery(mux *http.ServeMux) {
	admin := func(fn func(http.ResponseWriter, *http.Request, engine.Principal)) http.HandlerFunc {
		return s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
			if !p.Admin {
				fail(w, engine.ErrDenied)
				return
			}
			fn(w, r, p)
		})
	}
	mux.HandleFunc("POST /api/v1/resources/discover", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req resourceScope
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		v, e := scanResources(ctx, s, req)
		respond(w, v, e)
	}))
	mux.HandleFunc("POST /api/v1/resources/import", admin(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		var req struct {
			resourceScope
			Selected []selectedResource `json:"selected"`
		}
		if e := decode(w, r, &req); e != nil {
			fail(w, e)
			return
		}
		if len(req.Selected) == 0 || len(req.Selected) > 20 {
			fail(w, errors.New("select 1–20 resources"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		v, e := scanResources(ctx, s, req.resourceScope)
		if e != nil {
			fail(w, e)
			return
		}
		type result struct {
			Key     string `json:"key"`
			ID      string `json:"id,omitempty"`
			State   string `json:"state"`
			Message string `json:"message,omitempty"`
		}
		results := []result{}
		for _, x := range req.Selected {
			r := result{Key: x.Key, State: "rejected", Message: "来源已变化或不可导入，请重新发现"}
			for _, c := range v.Candidates {
				if c.Origin.Key != x.Key || c.Origin.Digest != x.Digest {
					continue
				}
				if c.State == "imported" && !x.Update {
					r.State = "already_imported"
					r.ID = c.Existing
					r.Message = ""
					break
				}
				if x.Update {
					if c.State != "changed" || !c.CanUpdate || x.Revision != c.Revision {
						break
					}
					var err error
					switch c.Kind {
					case "skill":
						err = s.Store.UpdateDiscoveredSkill(p, c.Existing, x.Revision, *c.skill, c.Origin)
					case "mcp":
						err = s.Store.UpdateDiscoveredMCP(p, c.Existing, x.Revision, *c.mcp, c.Origin)
					default:
						err = engine.ErrDenied
					}
					if err == nil {
						r.State = "updated"
						r.ID = c.Existing
						r.Message = ""
					} else {
						r.Message = "更新被拒绝，请重新检查版本、停用状态和来源"
					}
					break
				}
				if c.State != "ready" {
					break
				}
				var err error
				switch c.Kind {
				case "mcp":
					var m engine.MCPServer
					m, err = s.Store.ImportDiscoveredMCP(p, *c.mcp, c.Origin)
					r.ID = m.ID
				case "skill":
					r.ID, err = s.Store.ImportDiscoveredSkill(p, *c.skill, c.Origin)
				default:
					err = errors.New("resource cannot be imported")
				}
				if err == nil {
					r.State = "imported"
					r.Message = ""
				} else {
					r.ID = ""
					r.Message = "导入失败，请检查程序可用性或重复来源"
				}
				break
			}
			results = append(results, r)
		}
		write(w, 200, map[string]any{"results": results})
	}))
}

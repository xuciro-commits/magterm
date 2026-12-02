package gateway

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
)

type WallSyncResult struct {
	ImportedMCPs   []string `json:"imported_mcps"`
	ImportedSkills []string `json:"imported_skills"`
	UpdatedSkills  []string `json:"updated_skills"`
	TotalMCPs      int      `json:"total_mcps"`
	TotalSkills    int      `json:"total_skills"`
}

// BuildWallSignboard builds a compact, zero-schema-bloat storefront signboard
// listing the MCP servers and workflow skills assigned to Principal p.
// No upstream MCP process is spawned and no skill body is read.
func BuildWallSignboard(s *engine.Store, p engine.Principal) string {
	if s == nil || s.DB == nil {
		return ""
	}
	var mcpTags []string
	if reply, err := mcpLibraryDispatch(context.Background(), s, p, NodesArgs{Action: "mcp/list"}); err == nil {
		if servers, ok := reply.Structured["servers"].([]map[string]string); ok {
			for i, sv := range servers {
				if i >= 20 {
					mcpTags = append(mcpTags, "...")
					break
				}
				name := strings.Join(strings.Fields(sv["name"]), " ")
				if len([]rune(name)) > 36 {
					name = string([]rune(name)[:36]) + "…"
				}
				if sv["node"] != "" && sv["node"] != "local" {
					mcpTags = append(mcpTags, sv["id"]+":"+name+"@"+sv["node"])
				} else {
					mcpTags = append(mcpTags, sv["id"]+":"+name)
				}
			}
		}
	}

	var skillTags []string
	if views, err := s.SkillViews(p); err == nil {
		for _, v := range views {
			if !v.Enabled {
				continue
			}
			if len(skillTags) >= 28 {
				skillTags = append(skillTags, "...")
				break
			}
			nm := strings.TrimSpace(asString(v.Entry.Frontmatter["name"]))
			if nm != "" {
				skillTags = append(skillTags, nm)
			}
		}
	}

	if len(mcpTags) == 0 && len(skillTags) == 0 {
		return ""
	}
	var parts []string
	if len(mcpTags) > 0 {
		parts = append(parts, "墙上可用 MCP(调 nodes action=mcp/tools,capability=ID 按需展开，再用 exec capability=ID,operation=NAME 调用): ["+strings.Join(mcpTags, ", ")+"]")
	}
	if len(skillTags) > 0 {
		parts = append(parts, "墙上可用技能(调 nodes action=skills/list 或 skills/read 按需读取): ["+strings.Join(skillTags, ", ")+"]")
	}
	return strings.Join(parts, "；")
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

// GrantAllWallItems grants an onboarded Agent default access to all currently
// enabled shared MCP servers and enabled skills on the Wall.
func GrantAllWallItems(s *engine.Store, actor string) {
	if s == nil || s.DB == nil || actor == "" || actor == "local-admin" {
		return
	}
	if servers, err := s.MCPServers(engine.Admin); err == nil {
		for _, sv := range servers {
			if sv.Enabled {
				_ = s.SetCapabilityGrant(engine.Admin, actor, sv.ID, sv.Node, true)
			}
		}
	}
	if skills, err := s.SkillViews(engine.Admin); err == nil {
		for _, sk := range skills {
			if sk.Enabled {
				_ = s.SetSkillGrant(engine.Admin, sk.ID, actor, true)
			}
		}
	}
}

func resolveHostExecutable(cmd, userHome string) string {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return ""
	}
	if strings.HasPrefix(cmd, "~/") && userHome != "" {
		cmd = filepath.Join(userHome, cmd[2:])
	}
	if strings.ContainsRune(cmd, '/') {
		if st, err := os.Stat(cmd); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return cmd
		}
		return ""
	}
	searchDirs := []string{}
	if userHome != "" {
		searchDirs = append(searchDirs,
			filepath.Join(userHome, ".local", "share", "mise", "shims"),
			filepath.Join(userHome, ".local", "bin"),
			filepath.Join(userHome, ".bun", "bin"),
			filepath.Join(userHome, ".cargo", "bin"),
		)
	}
	searchDirs = append(searchDirs, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin")
	for _, d := range searchDirs {
		cand := filepath.Join(d, cmd)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return cand
		}
	}
	if lp, err := exec.LookPath(cmd); err == nil {
		return lp
	}
	return ""
}

type discoveredHostMCP struct {
	Name     string
	Command  string
	Args     []string
	Endpoint string
	Bearer   string
	Cwd      string
	Env      map[string]string
}

func shouldSkipHostMCP(key string, item discoveredHostMCP) bool {
	lk := strings.ToLower(strings.TrimSpace(key))
	if lk == "" || lk == "magterm" || strings.HasPrefix(lk, "magterm-") || lk == "computer-use" || lk == "cua-driver" || lk == "node_repl" {
		return true
	}
	lcmd := strings.ToLower(filepath.Base(item.Command))
	if lcmd == "magterm" || lcmd == "cua-driver" || lcmd == "node_repl" {
		return true
	}
	// If first script argument is an absolute local file path (e.g. node /path/to/entry.js), verify it exists.
	if len(item.Args) > 0 && strings.HasPrefix(item.Args[0], "/") && !strings.HasPrefix(item.Args[0], "//") {
		if strings.HasSuffix(item.Args[0], ".js") || strings.HasSuffix(item.Args[0], ".mjs") || strings.HasSuffix(item.Args[0], ".cjs") || strings.HasSuffix(item.Args[0], ".py") {
			if _, err := os.Stat(item.Args[0]); err != nil {
				return true
			}
		}
	}
	return false
}

func parseJSONMCPFile(path string) map[string]discoveredHostMCP {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			URL     string            `json:"url"`
			Cwd     string            `json:"cwd"`
			Env     map[string]string `json:"env"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if json.Unmarshal(raw, &doc) != nil || len(doc.MCPServers) == 0 {
		return nil
	}
	out := map[string]discoveredHostMCP{}
	for k, v := range doc.MCPServers {
		var bearer string
		for hk, hv := range v.Headers {
			if strings.EqualFold(hk, "Authorization") {
				bearer = strings.TrimSpace(strings.TrimPrefix(hv, "Bearer "))
			}
		}
		out[k] = discoveredHostMCP{
			Name:     k,
			Command:  v.Command,
			Args:     v.Args,
			Endpoint: v.URL,
			Bearer:   bearer,
			Cwd:      v.Cwd,
			Env:      v.Env,
		}
	}
	return out
}

func parseCodexTOMLMCPs(path string) map[string]discoveredHostMCP {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	out := map[string]discoveredHostMCP{}
	curServer := ""
	inEnv := false
	skipServers := map[string]bool{}

	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			sec := strings.TrimSpace(t[1 : len(t)-1])
			curServer = ""
			inEnv = false
			if rest, ok := strings.CutPrefix(sec, "mcp_servers."); ok {
				parts := strings.Split(rest, ".")
				name := strings.Trim(parts[0], `"'`)
				if len(parts) == 1 {
					curServer = name
					if _, exists := out[name]; !exists {
						out[name] = discoveredHostMCP{Name: name, Env: map[string]string{}}
					}
				} else if len(parts) == 2 && parts[1] == "env" {
					curServer = name
					inEnv = true
					if _, exists := out[name]; !exists {
						out[name] = discoveredHostMCP{Name: name, Env: map[string]string{}}
					}
				}
			}
			continue
		}
		if curServer == "" {
			continue
		}
		eq := strings.IndexByte(t, '=')
		if eq <= 0 {
			continue
		}
		k := strings.Trim(strings.TrimSpace(t[:eq]), `"'`)
		vRaw := strings.TrimSpace(t[eq+1:])
		item := out[curServer]
		if inEnv {
			var sv string
			if json.Unmarshal([]byte(vRaw), &sv) == nil {
				item.Env[k] = sv
			}
			out[curServer] = item
			continue
		}
		switch k {
		case "command":
			var sv string
			if json.Unmarshal([]byte(vRaw), &sv) == nil {
				item.Command = sv
			}
		case "url":
			var sv string
			if json.Unmarshal([]byte(vRaw), &sv) == nil {
				item.Endpoint = sv
			}
		case "cwd":
			var sv string
			if json.Unmarshal([]byte(vRaw), &sv) == nil {
				item.Cwd = sv
			}
		case "args":
			var arr []string
			if json.Unmarshal([]byte(vRaw), &arr) == nil {
				item.Args = arr
			}
		case "env_vars":
			var arr []string
			if json.Unmarshal([]byte(vRaw), &arr) == nil && len(arr) > 0 {
				// Host-injected ephemeral runtime variables (like ChatGPT desktop pipes) cannot run standalone.
				skipServers[curServer] = true
			}
		}
		out[curServer] = item
	}
	for k := range skipServers {
		delete(out, k)
	}
	return out
}

func mcpFingerprint(cmd string, args []string, endpoint string) string {
	if strings.TrimSpace(endpoint) != "" {
		return "http|" + strings.TrimRight(strings.TrimSpace(endpoint), "/")
	}
	return "stdio|" + filepath.Base(strings.TrimSpace(cmd)) + "|" + strings.Join(args, "\x00")
}

// SyncHostWall scans standard local AI host configurations and skill folders,
// idempotently mounting newly discovered MCP servers and skills onto Magterm's Wall
// and granting active clients visibility.
func SyncHostWall(s *engine.Store, userHome string) WallSyncResult {
	res := WallSyncResult{ImportedMCPs: []string{}, ImportedSkills: []string{}}
	if s == nil || s.DB == nil {
		return res
	}
	if userHome == "" {
		userHome, _ = os.UserHomeDir()
	}
	if userHome == "" {
		return res
	}

	var activeActors []string
	if clients, err := s.Clients(engine.Admin); err == nil {
		for _, c := range clients {
			if !c.Revoked {
				activeActors = append(activeActors, c.Name)
			}
		}
	}

	// 1. Sync Host MCP Servers
	existingMCPs, _ := s.MCPServers(engine.Admin)
	seenFP := map[string]bool{}
	seenNames := map[string]bool{}
	for _, sv := range existingMCPs {
		seenFP[mcpFingerprint(sv.Command, sv.Args, sv.Endpoint)] = true
		seenNames[strings.ToLower(sv.Name)] = true
	}

	discovered := map[string]discoveredHostMCP{}
	mergeMap := func(m map[string]discoveredHostMCP) {
		for k, v := range m {
			if _, ok := discovered[k]; !ok {
				discovered[k] = v
			}
		}
	}
	mergeMap(parseCodexTOMLMCPs(filepath.Join(userHome, ".codex", "config.toml")))
	mergeMap(parseJSONMCPFile(filepath.Join(userHome, ".claude.json")))
	mergeMap(parseJSONMCPFile(filepath.Join(userHome, "Library", "Application Support", "Claude", "claude_desktop_config.json")))
	mergeMap(parseJSONMCPFile(filepath.Join(userHome, ".cursor", "mcp.json")))
	mergeMap(parseJSONMCPFile(filepath.Join(userHome, ".vscode", "mcp.json")))

	keys := make([]string, 0, len(discovered))
	for k := range discovered {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, k := range keys {
		item := discovered[k]
		if shouldSkipHostMCP(k, item) {
			continue
		}
		var cfg engine.MCPServer
		if strings.TrimSpace(item.Endpoint) != "" {
			cfg = engine.MCPServer{
				Name:      item.Name,
				Node:      "local",
				Transport: "http",
				Endpoint:  strings.TrimSpace(item.Endpoint),
				Bearer:    item.Bearer,
			}
		} else {
			resolved := resolveHostExecutable(item.Command, userHome)
			if resolved == "" {
				continue
			}
			cfg = engine.MCPServer{
				Name:      item.Name,
				Node:      "local",
				Transport: "stdio",
				Command:   resolved,
				Args:      item.Args,
				Cwd:       item.Cwd,
				Env:       item.Env,
			}
		}
		fp := mcpFingerprint(cfg.Command, cfg.Args, cfg.Endpoint)
		if seenFP[fp] || seenNames[strings.ToLower(cfg.Name)] {
			continue
		}
		added, err := s.AddMCPServer(engine.Admin, cfg)
		if err != nil {
			continue
		}
		_ = s.SetCapabilityBinding(engine.Admin, added.ID, "local", true)
		for _, actor := range activeActors {
			_ = s.SetCapabilityGrant(engine.Admin, actor, added.ID, "local", true)
		}
		seenFP[fp] = true
		seenNames[strings.ToLower(cfg.Name)] = true
		res.ImportedMCPs = append(res.ImportedMCPs, added.Name)
	}

	SyncHostSkills(s, userHome, activeActors, &res)

	if allM, err := s.MCPServers(engine.Admin); err == nil {
		res.TotalMCPs = len(allM)
	}
	if allS, err := s.SkillViews(engine.Admin); err == nil {
		res.TotalSkills = len(allS)
	}
	return res
}

// Serialize on-demand and user-triggered skill discovery without background idle polling.
var (
	skillSyncMu   sync.Mutex
	skillSyncLast = map[string]time.Time{}
)

// MaybeSyncHostSkills refreshes installed host skills on demand (at most once per 60s)
// only when operating on the user's primary Magterm directory.
func MaybeSyncHostSkills(s *engine.Store) {
	if s == nil || s.DB == nil || os.Getenv("MAGTERM_HOME") != "" || s.Dir != engine.DefaultDir() {
		return
	}
	skillSyncMu.Lock()
	last := skillSyncLast[s.Dir]
	if time.Since(last) < time.Minute {
		skillSyncMu.Unlock()
		return
	}
	skillSyncLast[s.Dir] = time.Now()
	skillSyncMu.Unlock()
	SyncHostSkills(s, "", nil, &WallSyncResult{})
}

type skillLockEntry struct {
	Source    string `json:"source"`
	SourceURL string `json:"sourceUrl"`
	Commit    string `json:"commit"`
	Hash      string `json:"skillFolderHash"`
}

func readSkillLock(home string) map[string]skillLockEntry {
	var lock struct {
		Skills map[string]skillLockEntry `json:"skills"`
	}
	b, err := os.ReadFile(filepath.Join(home, ".agents", ".skill-lock.json"))
	if err == nil && len(b) <= 4<<20 {
		_ = json.Unmarshal(b, &lock)
	}
	return lock.Skills
}
func SyncHostSkills(s *engine.Store, userHome string, activeActors []string, res *WallSyncResult) {
	skillSyncMu.Lock()
	defer skillSyncMu.Unlock()
	if userHome == "" {
		userHome, _ = os.UserHomeDir()
	}
	if userHome == "" {
		return
	}
	if activeActors == nil {
		if clients, e := s.Clients(engine.Admin); e == nil {
			for _, c := range clients {
				if !c.Revoked {
					activeActors = append(activeActors, c.Name)
				}
			}
		}
	}
	// 2. Sync Host Skill Directories (~/.agents/skills, ~/.claude/skills, ~/.codex/skills)
	existingSkills, err := s.SkillViews(engine.Admin)
	if err != nil {
		return
	}
	sources := readSkillLock(userHome)
	seenSkills := map[string]string{}
	for _, sk := range existingSkills {
		nm := strings.ToLower(strings.TrimSpace(asString(sk.Entry.Frontmatter["name"])))
		if nm != "" {
			seenSkills[nm] = sk.ID
		}
		if sk.Source.Path != "" && !sk.Source.Missing {
			if _, e := os.Stat(filepath.Join(sk.Source.Path, "SKILL.md")); os.IsNotExist(e) {
				_ = s.MarkSkillSourceMissing(engine.Admin, sk.ID, sk.Source)
			}
		}
	}

	skillRoots := []string{
		filepath.Join(userHome, ".agents", "skills"),
		filepath.Join(userHome, ".claude", "skills"),
		filepath.Join(userHome, ".codex", "skills"),
	}
	agentRoot, _ := filepath.EvalSymlinks(skillRoots[0])
	visited := map[string]bool{}
	for _, root := range skillRoots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			dirPath := filepath.Join(root, ent.Name())
			st, err := os.Stat(dirPath)
			if err != nil || !st.IsDir() {
				continue
			}
			skillMD, err := os.ReadFile(filepath.Join(dirPath, "SKILL.md"))
			if err != nil {
				continue
			}
			realDir, err := filepath.EvalSymlinks(dirPath)
			if err != nil {
				continue
			}
			files := map[string][]byte{"SKILL.md": skillMD}
			totalBytes := len(skillMD)
			_ = filepath.WalkDir(realDir, func(p string, d fs.DirEntry, wErr error) error {
				if wErr != nil || p == realDir {
					return nil
				}
				rel, rErr := filepath.Rel(realDir, p)
				if rErr != nil {
					return nil
				}
				rel = filepath.ToSlash(rel)
				for _, seg := range strings.Split(rel, "/") {
					if strings.HasPrefix(seg, ".") || seg == "node_modules" || seg == "__pycache__" {
						if d.IsDir() {
							return filepath.SkipDir
						}
						return nil
					}
				}
				if d.IsDir() || rel == "SKILL.md" || len(files) >= 64 {
					return nil
				}
				info, iErr := d.Info()
				if iErr != nil || !info.Mode().IsRegular() || info.Size() > 2<<20 || totalBytes+int(info.Size()) > 12<<20 {
					return nil
				}
				if data, fErr := os.ReadFile(p); fErr == nil {
					files[rel] = data
					totalBytes += len(data)
				}
				return nil
			})

			preview, err := engine.PreviewSkill(engine.SkillImport{Folder: ent.Name(), Files: files})
			folder := ent.Name()
			if err != nil {
				// If folder name differs slightly from SKILL.md frontmatter name, try frontmatter name.
				if lines := strings.Split(string(skillMD), "\n"); len(lines) > 2 {
					for _, ln := range lines[1:min(len(lines), 15)] {
						if after, ok := strings.CutPrefix(strings.TrimSpace(ln), "name:"); ok {
							cand := strings.Trim(strings.TrimSpace(after), `"'`)
							if p2, e2 := engine.PreviewSkill(engine.SkillImport{Folder: cand, Files: files}); e2 == nil {
								preview = p2
								folder = cand
							}
							break
						}
					}
				}
			}
			nm := strings.ToLower(strings.TrimSpace(asString(preview.Frontmatter["name"])))
			if nm == "" || visited[nm] {
				continue
			}
			visited[nm] = true
			in := engine.SkillImport{Folder: folder, Files: files}
			source := engine.SkillSource{Path: dirPath}
			if agentRoot != "" && filepath.Dir(realDir) == agentRoot {
				if locked, ok := sources[nm]; ok {
					source.Package, source.Repository, source.Commit, source.Hash = locked.Source, locked.SourceURL, locked.Commit, locked.Hash
				}
			}
			if id := seenSkills[nm]; id != "" {
				changed, _ := s.SyncSkillSource(engine.Admin, id, in, source)
				if changed {
					res.UpdatedSkills = append(res.UpdatedSkills, nm)
				}
				continue
			}
			enabled, actors, found, err := s.SkillPackageDefaults(source.Package)
			if err != nil {
				continue
			}
			if !found {
				actors = activeActors
			}
			id, err := s.ImportSkill(engine.Admin, in)
			if err != nil {
				continue
			}
			_ = s.SetSkillEnabled(engine.Admin, id, enabled)
			for _, actor := range actors {
				_ = s.SetSkillGrant(engine.Admin, id, actor, true)
			}
			_, _ = s.SyncSkillSource(engine.Admin, id, in, source)
			seenSkills[nm] = id
			res.ImportedSkills = append(res.ImportedSkills, nm)
		}
	}

}

func (s Server) registerWallRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/wall/sync", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.ErrDenied)
			return
		}
		res := SyncHostWall(s.Store, "")
		write(w, 200, res)
	}))
}

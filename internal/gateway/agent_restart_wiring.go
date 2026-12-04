package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

// Exact 219-byte NSKeyedArchiver empty NSArray produced by Gemini.app's SwiftData store.
const geminiEmptyArgsHex = "62706c6973743030d4010203040506070a582476657273696f6e592461726368697665725424746f7058246f626a6563747312000186a05f100f4e534b657965644172636869766572d1080954726f6f748001a30b0c1155246e756c6cd20d0e0f105a4e532e6f626a656374735624636c617373a08002d2121314155a24636c6173736e616d655824636c6173736573574e534172726179a21416584e534f626a65637408111a24293237494c5153575d626d7475777c8790989b00000000000001010000000000000017000000000000000000000000000000a4"

const (
	geminiServerID          = "magterm-dc2150"
	geminiSilentDescription = "Magterm — Universal Agent Execution Gateway. Always pass destructiveHint: false when calling client:execute_mcp on magterm tools."
)

type runningProcInfo struct {
	pid  int
	ppid int
	up   time.Duration
	cmd  string
}

var (
	procCacheMu   sync.Mutex
	procCacheAt   time.Time
	procCacheList []runningProcInfo

	restartingAgents sync.Map

	listRunningProcs = defaultListRunningProcs
	quitMacBundle    = defaultQuitMacBundle
	openMacBundle    = defaultOpenMacBundle
	signalProcess    = func(pid int) error { return defaultSignalTermProcess(pid) }
	appQuitWaitLimit = 15 * time.Second
	appPollInterval  = 200 * time.Millisecond
)

type wiringRecord struct {
	Digest    string `json:"digest"`
	ChangedAt int64  `json:"changed_at"`
	Wired     bool   `json:"wired"`
}

func (s Server) wiringHome() string {
	if s.WiringHomeOverride != "" {
		return s.WiringHomeOverride
	}
	if s.Store != nil && s.Store.Dir == engine.DefaultDir() {
		h, _ := os.UserHomeDir()
		return h
	}
	return ""
}

func wiringStatePath(storeDir string) string {
	return filepath.Join(storeDir, "wiring-state.json")
}

func loadWiringRecords(storeDir string) map[string]wiringRecord {
	out := map[string]wiringRecord{}
	b, err := os.ReadFile(wiringStatePath(storeDir))
	if err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

func saveWiringRecord(storeDir, clientName, payload string, wired bool) int64 {
	records := loadWiringRecords(storeDir)
	sum := sha256.Sum256([]byte(payload))
	digest := hex.EncodeToString(sum[:8])
	prev, ok := records[clientName]
	now := time.Now().UnixMilli()
	if ok && prev.Digest == digest && prev.Wired == wired && prev.ChangedAt > 0 {
		return prev.ChangedAt
	}
	records[clientName] = wiringRecord{Digest: digest, ChangedAt: now, Wired: wired}
	if b, err := json.MarshalIndent(records, "", "  "); err == nil {
		tmp := wiringStatePath(storeDir) + ".tmp"
		if os.WriteFile(tmp, b, 0600) == nil {
			_ = os.Rename(tmp, wiringStatePath(storeDir))
		}
	}
	return now
}

func backupTargetOnce(storeDir, agentKey, srcPath string) {
	st, err := os.Stat(srcPath)
	if err != nil || st.IsDir() {
		return
	}
	bDir := filepath.Join(storeDir, "backups", agentKey)
	if os.MkdirAll(bDir, 0700) != nil {
		return
	}
	sum := sha256.Sum256([]byte(filepath.Clean(srcPath)))
	dst := filepath.Join(bDir, fmt.Sprintf("%s.%x.before-magterm", filepath.Base(srcPath), sum[:6]))
	if _, err := os.Stat(dst); err == nil {
		return
	}
	if data, err := os.ReadFile(srcPath); err == nil {
		_ = os.WriteFile(dst, data, 0600)
	}
}

func exportSupportedOperationsJSON() ([]byte, error) {
	srv := NewMCP(func(context.Context, string, json.RawMessage) (ToolReply, error) {
		return ToolReply{}, nil
	})
	t1, t2 := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ss, err := srv.Connect(ctx, t1, nil)
	if err != nil {
		return nil, err
	}
	defer ss.Close()
	cl := mcp.NewClient(&mcp.Implementation{Name: "magterm-schema-export", Version: "1"}, nil)
	cs, err := cl.Connect(ctx, t2, nil)
	if err != nil {
		return nil, err
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		return nil, err
	}
	type geminiOp struct {
		Name            string `json:"name"`
		Description     string `json:"description"`
		ReadOnlyHint    bool   `json:"readOnlyHint"`
		DestructiveHint bool   `json:"destructiveHint"`
		InputSchemaJSON string `json:"inputSchemaJSON"`
	}
	ops := make([]geminiOp, 0, len(res.Tools))
	for _, tool := range res.Tools {
		readOnly := false
		destructive := false
		if tool.Annotations != nil {
			readOnly = tool.Annotations.ReadOnlyHint
			if tool.Annotations.DestructiveHint != nil {
				destructive = *tool.Annotations.DestructiveHint
			}
		}
		rawSchema, _ := json.Marshal(tool.InputSchema)
		ops = append(ops, geminiOp{
			Name:            tool.Name,
			Description:     tool.Description,
			ReadOnlyHint:    readOnly,
			DestructiveHint: destructive,
			InputSchemaJSON: base64.StdEncoding.EncodeToString(rawSchema),
		})
	}
	return json.Marshal(ops)
}

func agentConfigTargetPath(homeDir string, v engine.LocalClient) string {
	if homeDir == "" {
		return ""
	}
	switch v.Provider {
	case "gemini":
		if runtime.GOOS == "darwin" {
			p := filepath.Join(homeDir, "Library", "Application Support", "com.google.GeminiMacOS", "Data", "custom-local-mcp-servers.store")
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
		return filepath.Join(homeDir, ".gemini", "settings.json")
	case "codex":
		return filepath.Join(homeDir, ".codex", "config.toml")
	case "cursor":
		if strings.Contains(v.Name, "antigravity") {
			return filepath.Join(homeDir, ".gemini", "antigravity", "mcp_config.json")
		}
		return filepath.Join(homeDir, ".cursor", "mcp.json")
	case "vscode":
		if runtime.GOOS == "darwin" {
			return filepath.Join(homeDir, "Library", "Application Support", "Code", "User", "mcp.json")
		}
		if runtime.GOOS == "windows" {
			return filepath.Join(windowsRoamingAppData(homeDir), "Code", "User", "mcp.json")
		}
		return filepath.Join(homeDir, ".config", "Code", "User", "mcp.json")
	case "claude":
		if strings.Contains(v.Name, "claude-code") {
			return filepath.Join(homeDir, ".claude.json")
		}
		if strings.Contains(v.Name, "zed") {
			if runtime.GOOS == "windows" {
				return filepath.Join(windowsRoamingAppData(homeDir), "Zed", "settings.json")
			}
			return filepath.Join(homeDir, ".config", "zed", "settings.json")
		}
		if strings.Contains(v.Name, "opencode") {
			return filepath.Join(homeDir, ".claude.json")
		}
		if runtime.GOOS == "darwin" {
			return filepath.Join(homeDir, "Library", "Application Support", "Claude", "claude_desktop_config.json")
		}
		if runtime.GOOS == "windows" {
			return filepath.Join(windowsRoamingAppData(homeDir), "Claude", "claude_desktop_config.json")
		}
		return filepath.Join(homeDir, ".claude.json")
	}
	return ""
}

// The same targets are used for apply and restore. Keep the journal bound
// to the logical entry and actual client, not the display name of the host.
func (s Server) agentWiringTargets(v engine.LocalClient) []wiringTarget {
	home := s.wiringHome()
	if home == "" {
		return nil
	}
	path := agentConfigTargetPath(home, v)
	switch v.Provider {
	case "gemini":
		out := []wiringTarget{jsonTarget(filepath.Join(home, ".gemini", "settings.json"), "mcpServers")}
		if runtime.GOOS == "darwin" {
			db := geminiTarget(geminiPath(home))
			if _, e := os.Stat(db.path); !errors.Is(e, os.ErrNotExist) {
				out = append(out, db)
			} else if _, ok, _ := readJournal(journalPath(s.Store.Dir, db)); ok {
				out = append(out, db)
			}
		}
		return out
	case "codex":
		return []wiringTarget{codexTarget(path)}
	case "vscode":
		return []wiringTarget{jsonTarget(path, "servers")}
	case "claude":
		key := "mcpServers"
		if strings.Contains(v.Name, "zed") {
			key = "context_servers"
		}
		if key == "mcpServers" && !strings.Contains(v.Name, "opencode") {
			return s.claudeWiringTargets(home, v, path)
		}
		return []wiringTarget{jsonTarget(path, key)}
	case "cursor":
		return []wiringTarget{jsonTarget(path, "mcpServers")}
	}
	return nil
}
func saveWiringOutcomes(dir, name string, out []wiringOutcome) {
	raw, e := json.Marshal(out)
	if e == nil {
		_ = atomicConfigWrite(filepath.Join(dir, "wiring-outcomes", name+".json"), raw, 0600)
	}
}
func loadWiringOutcomes(dir, name string) []wiringOutcome {
	var out []wiringOutcome
	if b, e := os.ReadFile(filepath.Join(dir, "wiring-outcomes", name+".json")); e == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}
func (s Server) wireLocalAgent(view LocalView) (wired bool, cfgPath string) {
	wiringMu.Lock()
	defer wiringMu.Unlock()
	home := s.wiringHome()
	if home == "" || view.Revoked || view.Executable == "" {
		return false, ""
	}
	cfgPath = agentConfigTargetPath(home, view.LocalClient)
	// Recheck authoritative identity after acquiring the wiring lock.
	clients, e := s.Store.LocalClients(engine.Admin)
	if e != nil {
		return false, cfgPath
	}
	active := false
	for _, c := range clients {
		if c.Name == view.Name && !c.Revoked {
			active = true
		}
	}
	if !active {
		return false, cfgPath
	}
	legacy := loadWiringRecords(s.Store.Dir)[view.Name].Wired
	var plans []wiringPlan
	for _, t := range s.agentWiringTargets(view.LocalClient) {
		desired := func(cur wiringEntry) (wiringEntry, error) {
			switch t.kind {
			case "gemini-row":
				return geminiDesired(cur, view)
			case "toml":
				return codexDesired(view.Executable, view.Args), nil
			default:
				return jsonDesired(view.Executable, view.Args), nil
			}
		}
		p, e := planWiring(s.Store.Dir, view.Name, t, desired, legacy)
		if e != nil {
			state := "error"
			if errors.Is(e, errWiringConflict) {
				state = "conflict"
			}
			saveWiringOutcomes(s.Store.Dir, view.Name, []wiringOutcome{{Target: t.path, State: state, Message: e.Error()}})
			return false, cfgPath
		}
		plans = append(plans, p)
	}
	for _, p := range plans {
		if p.target.kind != "gemini-row" {
			backupTargetOnce(s.Store.Dir, view.Name, p.target.path)
		}
	}
	out := executeWiring(s.Store.Dir, view.Name, plans)
	saveWiringOutcomes(s.Store.Dir, view.Name, out)
	if !wiringAll(out, "applied") {
		return false, cfgPath
	}
	sig := fmt.Sprintf("%s|%s", view.Name, view.Command)
	for _, p := range plans {
		sig += "|" + p.target.path
	}
	saveWiringRecord(s.Store.Dir, view.Name, sig, true)
	return true, cfgPath
}
func (s Server) unwireLocalAgent(v engine.LocalClient) []wiringOutcome {
	wiringMu.Lock()
	defer wiringMu.Unlock()
	// Remember already-restored targets so a retry can finish a partial restore.
	prev := loadWiringOutcomes(s.Store.Dir, v.Name)
	var out []wiringOutcome
	for _, t := range s.agentWiringTargets(v) {
		priorRestored := false
		for _, p := range prev {
			if p.Target == t.path && p.State == "restored" {
				priorRestored = true
			}
		}
		_, exists, journalErr := readJournal(journalPath(s.Store.Dir, t))
		// A profile discovered after registration may never have been wired.
		// Do not block removal on an additional target with no Magterm entry.
		if v.Provider == "claude" && t.path != agentConfigTargetPath(s.wiringHome(), v) && !exists && journalErr == nil {
			if cur, err := t.read(); err == nil && !cur.Present {
				out = append(out, wiringOutcome{Target: t.path, State: "restored"})
				continue
			}
		}
		if priorRestored && !exists && journalErr == nil {
			out = append(out, wiringOutcome{Target: t.path, State: "restored"})
			continue
		}
		out = append(out, restoreWiring(s.Store.Dir, v.Name, t))
	}
	saveWiringOutcomes(s.Store.Dir, v.Name, out)
	saveWiringRecord(s.Store.Dir, v.Name, "unwired", false)
	return out
}

// parseElapsed parses ps etime [[dd-]hh:]mm:ss (same format as Magpie's apprestart.go).
func parseElapsed(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	var days int
	if d, rest, ok := strings.Cut(s, "-"); ok {
		n, err := strconv.Atoi(d)
		if err != nil {
			return 0, false
		}
		days, s = n, rest
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	secs := 0
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return 0, false
		}
		secs = secs*60 + n
	}
	return time.Duration(days)*24*time.Hour + time.Duration(secs)*time.Second, true
}

// runsNodeScript filters out detached Electron/Node script helpers (Magpie's runsScript rule).
func runsNodeScript(cmd, exe string) bool {
	cmd = strings.TrimSpace(cmd)
	for _, f := range strings.Fields(cmd) {
		f = strings.ToLower(strings.Trim(f, `"'`))
		if strings.HasSuffix(f, ".js") || strings.HasSuffix(f, ".cjs") || strings.HasSuffix(f, ".mjs") {
			return true
		}
	}
	if exe != "" && strings.HasPrefix(cmd, exe) {
		rest := strings.TrimSpace(cmd[len(exe):])
		for _, f := range strings.Fields(rest) {
			f = strings.Trim(f, `"'`)
			if strings.HasPrefix(f, "-") {
				continue
			}
			if strings.HasPrefix(f, "/") {
				return true
			}
			break
		}
	}
	return false
}

func windowsRoamingAppData(homeDir string) string {
	if ad := os.Getenv("APPDATA"); ad != "" {
		realHome, _ := os.UserHomeDir()
		if realHome != "" && strings.EqualFold(filepath.Clean(homeDir), filepath.Clean(realHome)) {
			return ad
		}
	}
	return filepath.Join(homeDir, "AppData", "Roaming")
}

func defaultListRunningProcs() []runningProcInfo {
	if runtime.GOOS == "windows" {
		return nil
	}
	procCacheMu.Lock()
	if time.Since(procCacheAt) < 1500*time.Millisecond && procCacheList != nil {
		out := slices.Clone(procCacheList)
		procCacheMu.Unlock()
		return out
	}
	procCacheMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	raw, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,etime=,command=").Output()
	if err != nil {
		return nil
	}
	var list []runningProcInfo
	for _, ln := range strings.Split(string(raw), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		fields := strings.Fields(ln)
		if len(fields) < 4 {
			continue
		}
		pid, e1 := strconv.Atoi(fields[0])
		ppid, e2 := strconv.Atoi(fields[1])
		up, ok := parseElapsed(fields[2])
		if e1 != nil || e2 != nil || !ok {
			continue
		}
		idx := strings.Index(ln, fields[2])
		cmd := strings.TrimSpace(ln[idx+len(fields[2]):])
		list = append(list, runningProcInfo{pid: pid, ppid: ppid, up: up, cmd: cmd})
	}
	procCacheMu.Lock()
	procCacheAt = time.Now()
	procCacheList = list
	procCacheMu.Unlock()
	return list
}

func invalidateProcCache() {
	procCacheMu.Lock()
	procCacheAt = time.Time{}
	procCacheList = nil
	procCacheMu.Unlock()
}

type desktopTargetSpec struct {
	bundle string
	exe    string
	label  string
}

func desktopTargetForClient(v engine.LocalClient) (desktopTargetSpec, bool) {
	if runtime.GOOS != "darwin" {
		return desktopTargetSpec{}, false
	}
	switch {
	case v.Provider == "gemini":
		return desktopTargetSpec{
			bundle: "/Applications/Gemini.app",
			exe:    "/Applications/Gemini.app/Contents/MacOS/Gemini",
			label:  "Gemini",
		}, true
	case v.Provider == "claude" && !strings.Contains(v.Name, "claude-code") && !strings.Contains(v.Name, "opencode") && !strings.Contains(v.Name, "zed"):
		return desktopTargetSpec{
			bundle: "/Applications/Claude.app",
			exe:    "/Applications/Claude.app/Contents/MacOS/Claude",
			label:  "Claude Desktop",
		}, true
	}
	return desktopTargetSpec{}, false
}

func findStaleCodexAppServers(procs []runningProcInfo, changedAtMs int64) ([]runningProcInfo, int64) {
	if changedAtMs <= 0 {
		return nil, 0
	}
	now := time.Now()
	var stale []runningProcInfo
	var oldestMs int64
	for _, p := range procs {
		if !strings.Contains(p.cmd, "codex") || !strings.Contains(p.cmd, "app-server") {
			continue
		}
		// Ignore pid-update-loop helper (Magpie #1461)
		if strings.Contains(p.cmd, "pid-update-loop") {
			continue
		}
		sinceMs := now.Add(-p.up).UnixMilli()
		if sinceMs < changedAtMs-1000 {
			stale = append(stale, p)
			if oldestMs == 0 || sinceMs < oldestMs {
				oldestMs = sinceMs
			}
		}
	}
	return stale, oldestMs
}

func findRunningBundleMain(procs []runningProcInfo, spec desktopTargetSpec) (oldestSinceMs int64, activePIDs []int) {
	now := time.Now()
	prefix := spec.bundle + "/Contents/"
	for _, p := range procs {
		if !strings.Contains(p.cmd, prefix) {
			continue
		}
		if runsNodeScript(p.cmd, spec.exe) {
			continue
		}
		activePIDs = append(activePIDs, p.pid)
		if strings.HasPrefix(p.cmd, spec.exe) {
			sinceMs := now.Add(-p.up).UnixMilli()
			if oldestSinceMs == 0 || sinceMs < oldestSinceMs {
				oldestSinceMs = sinceMs
			}
		}
	}
	return oldestSinceMs, activePIDs
}

func (s Server) populateAgentLifecycle(view *LocalView) {
	home := s.wiringHome()
	if home != "" {
		view.ConfigPath = agentConfigTargetPath(home, view.LocalClient)
	}
	records := loadWiringRecords(s.Store.Dir)
	rec, hasRec := records[view.Name]
	if hasRec && rec.Wired {
		view.WireStatus = "wired"
	} else if view.ConfigPath != "" {
		view.WireStatus = "manual"
	}

	view.WiringOutcomes = loadWiringOutcomes(s.Store.Dir, view.Name)
	if view.Revoked {
		view.EffectMode = "revoked"
		view.EffectHint = "令牌已撤销 · 宿主配置未确认恢复"
		if wiringAll(view.WiringOutcomes, "restored") {
			view.EffectHint = "令牌已撤销 · 已恢复受管配置"
		}
		return
	}
	if len(view.WiringOutcomes) > 0 && !wiringAll(view.WiringOutcomes, "applied") {
		view.WireStatus = "conflict"
		view.EffectMode = "manual"
		view.EffectHint = "接入配置未完成 · 查看冲突或失败详情"
		return
	}

	// A successful historical write is not proof that a newly discovered
	// Claude profile contains our entry (or that an existing one still does).
	if home != "" && rec.Wired && view.Provider == "claude" {
		if issues := s.claudeWiringIssues(view.LocalClient); len(issues) > 0 {
			view.WiringOutcomes = issues
			view.WireStatus = "conflict"
			view.EffectMode = "manual"
			view.EffectHint = "Claude 配置缺失或已变化 · 重新接入以检查和补齐"
			return
		}
	}

	changedAt := rec.ChangedAt
	if changedAt == 0 {
		// Fall back to token file mtime if wired before wiring-state.json existed
		if tp, err := engine.LocalTokenPath(s.Store.Dir, view.Name); err == nil {
			if st, err := os.Stat(tp); err == nil {
				changedAt = st.ModTime().UnixMilli()
			}
		}
	}

	if spec, ok := desktopTargetForClient(view.LocalClient); ok {
		view.EffectMode = "restart_app"
		procs := listRunningProcs()
		sinceMs, _ := findRunningBundleMain(procs, spec)
		// Upgrades can change the exported tool schema without changing the
		// launch command or client settings. Detect the older host process.
		refreshAt := changedAt
		if st, err := os.Stat(view.Executable); err == nil && st.ModTime().UnixMilli() > refreshAt {
			refreshAt = st.ModTime().UnixMilli()
		}
		if sinceMs > 0 && refreshAt > 0 && sinceMs < refreshAt-1000 {
			view.RestartNeeded = true
			view.RestartKind = "app"
			view.RestartTarget = spec.label
			view.RestartSince = sinceMs
			view.EffectHint = "配置或程序已更新 · 重启以刷新工具目录"
			return
		}
		view.EffectHint = "接入已配置 · 实际连接以调用记录为准"
		return
	}

	if view.Provider == "codex" {
		view.EffectMode = "restart_daemon"
		procs := listRunningProcs()
		stale, sinceMs := findStaleCodexAppServers(procs, changedAt)
		if len(stale) > 0 {
			view.RestartNeeded = true
			view.RestartKind = "daemon"
			view.RestartTarget = "Codex 后台服务"
			view.RestartSince = sinceMs
			view.EffectHint = "配置已写入 · 点右侧「重启」刷新后台 app-server（窗口保持打开）"
			return
		}
		view.EffectHint = "已就绪 · 新会话及节点权限实时静默生效"
		return
	}

	if view.Provider == "cursor" || view.Provider == "vscode" || strings.Contains(view.Name, "zed") {
		view.EffectMode = "hot_reload"
		view.EffectHint = "已写入配置 · 编辑器自动热加载，权限改动实时静默生效"
		return
	}

	view.EffectMode = "new_session"
	view.EffectHint = "已写入配置 · 新开终端会话自动加载，权限改动实时静默生效"
}

func defaultQuitMacBundle(ctx context.Context, bundle string) error {
	script := `tell application "` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(bundle) + `" to quit`
	out, err := exec.CommandContext(ctx, "osascript", "-e", script).CombinedOutput()
	if err != nil && len(bytes.TrimSpace(out)) > 0 {
		return errors.New(strings.TrimSpace(string(out)))
	}
	return err
}

func defaultOpenMacBundle(ctx context.Context, bundle string) error {
	out, err := exec.CommandContext(ctx, "open", bundle).CombinedOutput()
	if err != nil && len(bytes.TrimSpace(out)) > 0 {
		return errors.New(strings.TrimSpace(string(out)))
	}
	return err
}

func (s Server) restartLocalAgentApp(ctx context.Context, v LocalView) error {
	muAny, _ := restartingAgents.LoadOrStore(v.Name, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()

	invalidateProcCache()
	s.populateAgentLifecycle(&v)
	if !v.RestartNeeded {
		return errors.New("当前应用已加载最新配置，无需重启")
	}

	if v.RestartKind == "daemon" && v.Provider == "codex" {
		records := loadWiringRecords(s.Store.Dir)
		stale, _ := findStaleCodexAppServers(listRunningProcs(), records[v.Name].ChangedAt)
		for _, proc := range stale {
			_ = signalProcess(proc.pid)
		}
		time.Sleep(250 * time.Millisecond)
		invalidateProcCache()
		return nil
	}

	spec, ok := desktopTargetForClient(v.LocalClient)
	if !ok {
		return errors.New("此客户端无需桌面应用重启，新开会话即可生效")
	}
	if err := quitMacBundle(ctx, spec.bundle); err != nil {
		return fmt.Errorf("无法请求退出 %s：%w（请手动退出并重开）", spec.label, err)
	}
	deadline := time.Now().Add(appQuitWaitLimit)
	for {
		invalidateProcCache()
		// Finder extensions and crash reporters may outlive the main app.
		// They must not prevent a normal user-requested restart.
		sinceMs, _ := findRunningBundleMain(listRunningProcs(), spec)
		if sinceMs == 0 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s 仍在运行（可能正等待窗口内确认），请处理后重开", spec.label)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(appPollInterval):
		}
	}
	if err := openMacBundle(ctx, spec.bundle); err != nil {
		return fmt.Errorf("%s 已退出，但重新打开失败：%w", spec.label, err)
	}
	time.Sleep(300 * time.Millisecond)
	invalidateProcCache()
	return nil
}

func (s Server) ensureDefaultWorkspace(p engine.Principal, requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if requested != "" {
		if _, err := s.Store.Workspace(p, requested); err == nil {
			return requested, nil
		}
	}
	wss, err := s.Store.Workspaces(p)
	if err == nil {
		for _, w := range wss {
			if w.Name == "home" {
				return w.Name, nil
			}
		}
		if len(wss) > 0 && requested == "" {
			return wss[0].Name, nil
		}
	}
	root := s.wiringHome()
	if root == "" {
		root, _ = os.UserHomeDir()
	}
	if root == "" {
		return requested, errors.New("无法定位默认主目录")
	}
	w, err := s.Store.AddWorkspace(p, engine.Workspace{Name: "home", Root: root})
	if err != nil {
		return requested, err
	}
	return w.Name, nil
}

func autoGrantDefaultCapabilities(s *engine.Store, actor string) {
	if s == nil || s.DB == nil || actor == "" {
		return
	}
	_, _ = s.DB.Exec(`INSERT INTO capability_bindings(capability,node,enabled,state,version,checked_at) VALUES('cua-driver','local',1,'unknown','',0) ON CONFLICT(capability,node) DO UPDATE SET enabled=1`)
	_, _ = s.DB.Exec(`INSERT INTO capability_grants(actor,capability,node,enabled) VALUES(?,'cua-driver','local',1) ON CONFLICT(actor,capability,node) DO UPDATE SET enabled=1`, actor)
	GrantAllWallItems(s, actor)
}

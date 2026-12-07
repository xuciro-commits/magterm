package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

const (
	HumanQuietWindow       = 5 * time.Second
	SelfApprovalGuardDelay = 10 * time.Second
	agentStatusFilename    = "agent-status.json"
)

type HumanGateStatus struct {
	Paused    bool  `json:"paused"`
	Stopped   bool  `json:"stopped"`
	UpdatedAt int64 `json:"updated_at,omitempty"`
}

type RemoteStopReceipt struct {
	Node           string `json:"node"`
	Stopped        bool   `json:"stopped"`
	Native         bool   `json:"native,omitempty"`
	CancelledJobs  int    `json:"cancelled_jobs,omitempty"`
	ClosedSessions int    `json:"closed_sessions,omitempty"`
	ElapsedMs      int64  `json:"elapsed_ms"`
	Error          string `json:"error,omitempty"`
}

type HumanGateView struct {
	Paused         bool                `json:"paused"`
	Stopped        bool                `json:"stopped"`
	HumanBusy      bool                `json:"human_busy"`
	HumanIdleMs    int64               `json:"human_idle_ms"`
	AgentRecent    bool                `json:"agent_recent"`
	UpdatedAt      int64               `json:"updated_at,omitempty"`
	RemoteReceipts []RemoteStopReceipt `json:"remote_receipts,omitempty"`
}

type storeGateState struct {
	mu            sync.Mutex
	dir           string
	status        HumanGateStatus
	notify        chan struct{}
	lastAgentAtMs int64
	lastHumanAtMs int64
	hasSynthetic  bool
	useOSIdle     bool
}

var (
	gateMu     sync.Mutex
	gateByPath = map[string]*storeGateState{}
)

func gateDirKey(s *engine.Store) string {
	if s == nil || strings.TrimSpace(s.Dir) == "" {
		return ""
	}
	return filepath.Clean(s.Dir)
}

func gateForStore(s *engine.Store) *storeGateState {
	dir := gateDirKey(s)
	gateMu.Lock()
	defer gateMu.Unlock()
	if g, ok := gateByPath[dir]; ok {
		g.mu.Lock()
		disk := LoadGateStatusFromDir(dir)
		if disk.Paused != g.status.Paused || disk.Stopped != g.status.Stopped {
			g.status = disk
			close(g.notify)
			g.notify = make(chan struct{})
		}
		g.mu.Unlock()
		return g
	}
	g := &storeGateState{
		dir:       dir,
		status:    LoadGateStatusFromDir(dir),
		notify:    make(chan struct{}),
		useOSIdle: strings.TrimSpace(os.Getenv("MAGTERM_CUA_BIN")) == "" && (len(os.Args) == 0 || !strings.HasSuffix(os.Args[0], ".test")),
	}
	gateByPath[dir] = g
	return g
}

func ResetGateCacheForDir(dir string) {
	gateMu.Lock()
	delete(gateByPath, filepath.Clean(dir))
	gateMu.Unlock()
}

func LoadGateStatusFromDir(dir string) HumanGateStatus {
	if dir == "" {
		return HumanGateStatus{}
	}
	b, err := os.ReadFile(filepath.Join(dir, agentStatusFilename))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return HumanGateStatus{}
		}
		return HumanGateStatus{Stopped: true}
	}
	var strict struct {
		Paused    *bool  `json:"paused"`
		Stopped   *bool  `json:"stopped"`
		UpdatedAt *int64 `json:"updated_at"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&strict); err != nil {
		return HumanGateStatus{Stopped: true}
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return HumanGateStatus{Stopped: true}
	}
	if strict.Paused == nil || strict.Stopped == nil || strict.UpdatedAt == nil || *strict.UpdatedAt <= 0 {
		return HumanGateStatus{Stopped: true}
	}
	if *strict.Paused && *strict.Stopped {
		return HumanGateStatus{Stopped: true, UpdatedAt: *strict.UpdatedAt}
	}
	return HumanGateStatus{
		Paused:    !*strict.Stopped && *strict.Paused,
		Stopped:   *strict.Stopped,
		UpdatedAt: *strict.UpdatedAt,
	}
}

func SaveGateStatusToDir(dir string, st HumanGateStatus) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	st.Paused = !st.Stopped && st.Paused
	if st.UpdatedAt == 0 {
		st.UpdatedAt = time.Now().UnixMilli()
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	finalPath := filepath.Join(dir, agentStatusFilename)
	tmpPath := finalPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, finalPath)
}

func nextGateStatus(cur HumanGateStatus, op string) (HumanGateStatus, bool) {
	now := time.Now().UnixMilli()
	switch strings.ToLower(strings.TrimSpace(op)) {
	case "pause":
		if cur.Stopped {
			return cur, true
		}
		return HumanGateStatus{Paused: true, Stopped: false, UpdatedAt: now}, true
	case "resume":
		if cur.Stopped || !cur.Paused {
			return cur, true
		}
		return HumanGateStatus{Paused: false, Stopped: false, UpdatedAt: now}, true
	case "stop":
		return HumanGateStatus{Paused: false, Stopped: true, UpdatedAt: now}, true
	case "allow":
		return HumanGateStatus{Paused: false, Stopped: false, UpdatedAt: now}, true
	default:
		return cur, false
	}
}

type inFlightEntry struct {
	cancel context.CancelFunc
	done   chan struct{}
}

const maxInFlightDrainWait = 500 * time.Millisecond

var (
	inFlightGateMu  sync.Mutex
	inFlightSeq     atomic.Uint64
	inFlightByStore = map[string]map[uint64]*inFlightEntry{}
	reRemoteJobLine = regexp.MustCompile(`\b(?:id|job)=([a-zA-Z0-9_-]+)\b`)
	reRemoteSesLine = regexp.MustCompile(`\b(?:session|id)=([a-zA-Z0-9_-]+)\b`)
)

func RegisterInFlightDispatch(ctx context.Context, s *engine.Store) (context.Context, func()) {
	if s == nil || s.Dir == "" {
		return ctx, func() {}
	}
	key := filepath.Clean(s.Dir)
	dctx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	var finishOnce sync.Once
	id := inFlightSeq.Add(1)
	inFlightGateMu.Lock()
	m := inFlightByStore[key]
	if m == nil {
		m = map[uint64]*inFlightEntry{}
		inFlightByStore[key] = m
	}
	m[id] = &inFlightEntry{cancel: cancel, done: doneCh}
	inFlightGateMu.Unlock()
	return dctx, func() {
		finishOnce.Do(func() {
			inFlightGateMu.Lock()
			if cur := inFlightByStore[key]; cur != nil {
				delete(cur, id)
			}
			inFlightGateMu.Unlock()
			cancel()
			close(doneCh)
		})
	}
}

func postRegisterGateCheck(s *engine.Store, p engine.Principal) error {
	if p.Admin || !IsHumanGateStopped(s) {
		return nil
	}
	return engine.WithEffect(errors.New("智能体已被主人紧急熔断停止（请勿继续重试，等待主人恢复授权）"), engine.EffectNone)
}

func cancelInFlightDispatches(s *engine.Store, maxWait time.Duration) int {
	if s == nil || s.Dir == "" {
		return 0
	}
	key := filepath.Clean(s.Dir)
	inFlightGateMu.Lock()
	cur := inFlightByStore[key]
	entries := make([]*inFlightEntry, 0, len(cur))
	for k, ent := range cur {
		entries = append(entries, ent)
		delete(cur, k)
	}
	inFlightGateMu.Unlock()
	for _, ent := range entries {
		ent.cancel()
	}
	if len(entries) > 0 && maxWait > 0 {
		timer := time.NewTimer(maxWait)
		defer timer.Stop()
		for _, ent := range entries {
			select {
			case <-ent.done:
			case <-timer.C:
				return len(entries)
			}
		}
	}
	return len(entries)
}

func stopRemoteNodeJobs(s *engine.Store, n engine.Node) RemoteStopReceipt {
	t0 := time.Now()
	rec := RemoteStopReceipt{Node: n.Name}
	defer func() {
		rec.ElapsedMs = time.Since(t0).Milliseconds()
	}()
	rem, err := pinnedRemote(s, n, 3500*time.Millisecond)
	if err != nil {
		rec.Error = err.Error()
		return rec
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3500*time.Millisecond)
	defer cancel()

	rawGate, gErr := rem.Request(ctx, http.MethodPost, "/api/v1/human-gate", strings.NewReader(`{"op":"stop"}`))
	if gErr == nil {
		var parsed struct {
			Stopped        bool `json:"stopped"`
			NativeReceipt  bool `json:"native_receipt"`
			CancelledJobs  int  `json:"cancelled_jobs"`
			ClosedSessions int  `json:"closed_sessions"`
		}
		if json.Unmarshal(rawGate, &parsed) == nil && parsed.Stopped {
			rec.Stopped = true
			rec.Native = parsed.NativeReceipt || true
			rec.CancelledJobs = parsed.CancelledJobs
			rec.ClosedSessions = parsed.ClosedSessions
			return rec
		}
	}

	var errs []string
	if gErr != nil && !strings.Contains(gErr.Error(), "404") {
		errs = append(errs, "human_gate: "+gErr.Error())
	}
	jobsRep, jErr := rem.Dispatch(ctx, "jobs", json.RawMessage(`{"state":"active"}`))
	if jErr != nil {
		errs = append(errs, "jobs: "+jErr.Error())
	} else {
		for _, line := range strings.Split(jobsRep.Text, "\n") {
			if strings.Contains(line, "state=succeeded") || strings.Contains(line, "state=failed") || strings.Contains(line, "state=cancelled") {
				continue
			}
			if m := reRemoteJobLine.FindStringSubmatch(line); len(m) == 2 {
				rawKill, _ := json.Marshal(map[string]any{"id": m[1], "signal": "SIGKILL", "yield_ms": 150})
				if _, kErr := rem.Dispatch(ctx, "io", rawKill); kErr == nil {
					rec.CancelledJobs++
				} else {
					errs = append(errs, "kill("+m[1]+"): "+kErr.Error())
				}
			}
		}
	}
	sesRep, sErr := rem.Dispatch(ctx, "session", json.RawMessage(`{"action":"list"}`))
	if sErr != nil {
		errs = append(errs, "session_list: "+sErr.Error())
	} else {
		for _, line := range strings.Split(sesRep.Text, "\n") {
			if strings.Contains(line, "no active") || strings.Contains(line, "no matching") {
				continue
			}
			if m := reRemoteSesLine.FindStringSubmatch(line); len(m) == 2 {
				rawClose, _ := json.Marshal(map[string]any{"action": "close", "id": m[1]})
				if _, cErr := rem.Dispatch(ctx, "session", rawClose); cErr == nil {
					rec.ClosedSessions++
				} else {
					errs = append(errs, "close("+m[1]+"): "+cErr.Error())
				}
			}
		}
	}
	rec.Stopped = jErr == nil && sErr == nil && len(errs) == 0
	if len(errs) > 0 {
		rec.Error = strings.Join(errs, "; ")
	}
	return rec
}

func cancelActiveAgentJobs(s *engine.Store) []RemoteStopReceipt {
	if s == nil {
		return nil
	}
	_ = cancelInFlightDispatches(s, maxInFlightDrainWait)
	_ = s.CancelAllTasks(engine.Admin)
	var receipts []RemoteStopReceipt
	if nodes, nErr := s.Nodes(); nErr == nil && len(nodes) > 0 {
		var targets []engine.Node
		for _, n := range nodes {
			if !n.IsNativeSSH() {
				targets = append(targets, n)
			}
		}
		if len(targets) > 0 {
			receipts = make([]RemoteStopReceipt, len(targets))
			var wg sync.WaitGroup
			for i, n := range targets {
				wg.Add(1)
				go func(idx int, node engine.Node) {
					defer wg.Done()
					receipts[idx] = stopRemoteNodeJobs(s, node)
				}(i, n)
			}
			wg.Wait()
		}
	}
	cleanupCuaResources(s, "", "")
	_ = RevokeAllGlassTakeovers(s, "")
	return receipts
}

func ControlHumanGate(s *engine.Store, op string) (HumanGateView, error) {
	g := gateForStore(s)
	g.mu.Lock()
	next, ok := nextGateStatus(g.status, op)
	if !ok {
		g.mu.Unlock()
		return HumanGateView{}, errors.New("未知控制指令，仅支持 pause、resume、stop、allow")
	}
	if err := SaveGateStatusToDir(g.dir, next); err != nil {
		g.mu.Unlock()
		return HumanGateView{}, err
	}
	g.status = next
	close(g.notify)
	g.notify = make(chan struct{})
	g.mu.Unlock()

	if s != nil {
		_ = s.Audit("admin", "human_gate."+strings.ToLower(strings.TrimSpace(op)), g.dir)
	}
	var receipts []RemoteStopReceipt
	if next.Stopped {
		receipts = cancelActiveAgentJobs(s)
	}
	v := InspectHumanGate(s)
	v.RemoteReceipts = receipts
	return v, nil
}

func IsHumanGateStopped(s *engine.Store) bool {
	g := gateForStore(s)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.status.Stopped
}

func SetOSIdleEnabledForTest(s *engine.Store, enabled bool) {
	g := gateForStore(s)
	g.mu.Lock()
	g.useOSIdle = enabled
	g.mu.Unlock()
}

func RecordHumanInputAt(s *engine.Store, at time.Time) {
	g := gateForStore(s)
	g.mu.Lock()
	g.lastHumanAtMs = at.UnixMilli()
	g.hasSynthetic = true
	g.mu.Unlock()
}

func RecordLocalAgentActivity(s *engine.Store) {
	if s == nil {
		return
	}
	g := gateForStore(s)
	g.mu.Lock()
	g.lastAgentAtMs = time.Now().UnixMilli()
	g.mu.Unlock()
}

func LocalAgentActedRecently(s *engine.Store, window time.Duration) bool {
	if s == nil {
		return false
	}
	g := gateForStore(s)
	g.mu.Lock()
	last := g.lastAgentAtMs
	g.mu.Unlock()
	if last <= 0 {
		return false
	}
	return time.Since(time.UnixMilli(last)) < window
}

func humanIdleDuration(s *engine.Store, includeOS bool) (time.Duration, bool) {
	g := gateForStore(s)
	g.mu.Lock()
	lastMs := g.lastHumanAtMs
	hasSynth := g.hasSynthetic
	useOS := g.useOSIdle && includeOS
	g.mu.Unlock()

	idle := 24 * time.Hour
	observed := false
	if hasSynth && lastMs > 0 {
		d := time.Since(time.UnixMilli(lastMs))
		if d < 0 {
			d = 0
		}
		idle = d
		observed = true
	}
	if useOS {
		if osIdle, ok := osPhysicalHumanIdle(); ok {
			observed = true
			if osIdle < idle {
				idle = osIdle
			}
		}
	}
	return idle, observed
}

func InspectHumanGate(s *engine.Store) HumanGateView {
	g := gateForStore(s)
	g.mu.Lock()
	st := g.status
	g.mu.Unlock()
	idle, _ := humanIdleDuration(s, true)
	return HumanGateView{
		Paused:      st.Paused,
		Stopped:     st.Stopped,
		HumanBusy:   idle < HumanQuietWindow,
		HumanIdleMs: idle.Milliseconds(),
		AgentRecent: LocalAgentActedRecently(s, SelfApprovalGuardDelay),
		UpdatedAt:   st.UpdatedAt,
	}
}

func holdBudgetFromRaw(raw json.RawMessage, started time.Time) time.Duration {
	var opts struct {
		YieldMs    *int `json:"yield_ms"`
		WaitMs     *int `json:"wait_ms"`
		Background bool `json:"background"`
	}
	_ = json.Unmarshal(raw, &opts)
	if opts.Background {
		return 0
	}
	ms := resolveYieldMs(opts.YieldMs, opts.WaitMs, DefaultYieldMs, started)
	if ms <= 0 {
		return 0
	}
	if ms > MaxMCPYieldMs {
		ms = MaxMCPYieldMs
	}
	return time.Duration(ms) * time.Millisecond
}

func waitWhilePausedOrStopped(ctx context.Context, s *engine.Store, mutating bool, maxHold time.Duration) error {
	g := gateForStore(s)
	deadline := time.Now().Add(maxHold)
	for {
		g.mu.Lock()
		st := g.status
		ch := g.notify
		g.mu.Unlock()

		if st.Stopped {
			return engine.WithEffect(errors.New("智能体已被主人紧急熔断停止（请勿继续重试，等待主人恢复授权）"), engine.EffectNone)
		}
		if !mutating || !st.Paused {
			return nil
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return engine.WithEffect(errors.New("智能体当前处于主人暂停状态，本次操作未执行，请稍后再试"), engine.EffectNone)
		}
		timer := time.NewTimer(rem)
		select {
		case <-ctx.Done():
			timer.Stop()
			return engine.WithEffect(ctx.Err(), engine.EffectNone)
		case <-ch:
			timer.Stop()
		case <-timer.C:
			return engine.WithEffect(errors.New("智能体当前处于主人暂停状态，本次操作未执行，请稍后再试"), engine.EffectNone)
		}
	}
}

func isMutatingToolCall(name string, raw json.RawMessage) bool {
	switch name {
	case "exec":
		var v struct {
			Capability string `json:"capability"`
		}
		_ = json.Unmarshal(raw, &v)
		if v.Capability == "human" || v.Capability == "glass" || v.Capability == "collab" || v.Capability == "catalog" {
			return false
		}
		return true
	case "session":
		var v SessionArgs
		_ = json.Unmarshal(raw, &v)
		act := strings.ToLower(strings.TrimSpace(v.Action))
		if act == "" {
			if v.ID != "" && v.Command == "" {
				act = "list"
			} else {
				act = "open"
			}
		}
		return act != "list"
	case "io":
		var v IOArgs
		_ = json.Unmarshal(raw, &v)
		return v.Stdin != "" || v.StdinBase64 != "" || v.Signal != "" || v.EOF
	default:
		return false
	}
}

func CheckToolHumanGate(ctx context.Context, s *engine.Store, p engine.Principal, node, name string, raw json.RawMessage, started time.Time) error {
	if p.Admin {
		return nil
	}
	mutating := isMutatingToolCall(name, raw)
	hold := holdBudgetFromRaw(raw, started)
	if err := waitWhilePausedOrStopped(ctx, s, mutating, hold); err != nil {
		return err
	}
	if mutating && isLocalNode(node) {
		RecordLocalAgentActivity(s)
	}
	return nil
}

func isReadOnlyCuaOp(op string) bool {
	switch op {
	case "list_windows", "list_apps", "list_sessions", "get_session",
		"get_window_state", "get_desktop_state", "get_browser_state", "page",
		"get_screen_size", "get_cursor_position", "get_agent_cursor_state",
		"get_config", "get_recording_state", "check_permissions", "check_for_update",
		"get_guide", "health_report", "verify_state", "parse_visual_regions", "zoom":
		return true
	default:
		return false
	}
}

func targetsVirtualDisplaySession(node string, args map[string]any) bool {
	if args == nil {
		return false
	}
	sess, _ := args["session"].(string)
	sess = strings.TrimSpace(sess)
	if sess == "" {
		return false
	}
	cuaStateMu.Lock()
	defer cuaStateMu.Unlock()
	for _, d := range trackedDisplaysByNode[node] {
		if d.Session != "" && d.Session == sess {
			return true
		}
	}
	return false
}

func WaitCuaHumanGate(ctx context.Context, s *engine.Store, p engine.Principal, node string, v ExecArgs, args map[string]any, started time.Time) error {
	mutating := !isReadOnlyCuaOp(v.Operation) && v.Operation != "agent_display"
	var maxHold time.Duration
	if !v.Background {
		ms := resolveYieldMs(v.YieldMs, v.WaitMs, DefaultYieldMs, started)
		if ms > MaxMCPYieldMs {
			ms = MaxMCPYieldMs
		}
		if ms > 0 {
			maxHold = time.Duration(ms) * time.Millisecond
		}
	}
	if err := waitWhilePausedOrStopped(ctx, s, mutating, maxHold); err != nil {
		return err
	}
	if mutating && node == "local" && !targetsVirtualDisplaySession(node, args) {
		g := gateForStore(s)
		g.mu.Lock()
		checkCourtesy := !p.Admin || g.hasSynthetic
		g.mu.Unlock()
		if checkCourtesy {
			deadline := time.Now().Add(maxHold)
			for {
				if IsHumanGateStopped(s) {
					return engine.WithEffect(errors.New("智能体已被主人紧急熔断停止"), engine.EffectNone)
				}
				idle, observed := humanIdleDuration(s, !p.Admin)
				if !observed || idle >= HumanQuietWindow {
					break
				}
				waitNeeded := HumanQuietWindow - idle
				rem := time.Until(deadline)
				if rem <= 0 {
					return engine.WithEffect(fmt.Errorf("主人正在使用本机键鼠（静置 %dms < 5000ms 礼让窗口），本次物理屏幕操作未执行；可改用 agent_display 虚拟屏幕或稍后重试", idle.Milliseconds()), engine.EffectNone)
				}
				step := min(waitNeeded, min(rem, 100*time.Millisecond))
				timer := time.NewTimer(step)
				select {
				case <-ctx.Done():
					timer.Stop()
					return engine.WithEffect(ctx.Err(), engine.EffectNone)
				case <-timer.C:
				}
			}
		}
	}
	if mutating && node == "local" && !p.Admin {
		RecordLocalAgentActivity(s)
	}
	return nil
}

var humanAskHook func(*engine.Store, engine.HumanAskRecord)

func notifyHumanAskCreated(s *engine.Store, rec engine.HumanAskRecord) {
	if fn := humanAskHook; fn != nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn(s, rec)
		}()
		select {
		case <-done:
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func ResolveHumanAsk(s *engine.Store, jobID string, approved bool, replyText, source string) (engine.HumanAskRecord, bool, error) {
	replyText = strings.TrimSpace(replyText)
	summary := "owner approved"
	if !approved {
		summary = "owner denied"
	}
	if replyText != "" {
		summary += ": " + replyText
	}
	structured := map[string]any{
		"job":         jobID,
		"approved":    approved,
		"reply":       replyText,
		"answered_by": source,
	}
	mcpRes := mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: summary}},
		StructuredContent: structured,
	}
	rawBytes, err := json.Marshal(&mcpRes)
	if err != nil {
		return engine.HumanAskRecord{}, false, err
	}
	rec, won, ansErr := s.AnswerHumanAsk(jobID, approved, replyText, source, rawBytes)
	if ansErr == nil && won {
		go func() { _ = RevokeGlassTakeoverForJob(s, jobID) }()
	}
	return rec, won, ansErr
}

func (s Server) registerHumanGate(mux *http.ServeMux) {
	s.registerWebPushRoutes(mux)
	s.registerGlassSidecarRoutes(mux)
	mux.HandleFunc("GET /api/v1/human-gate", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		write(w, 200, InspectHumanGate(s.Store))
	}))
	mux.HandleFunc("GET /api/v1/human-asks", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		views, err := s.humanAskViews(r.URL.Query().Get("node"))
		respond(w, map[string]any{"asks": views}, err)
	}))
	mux.HandleFunc("POST /api/v1/human-asks/{id}/answer", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		var req struct {
			Approved bool   `json:"approved"`
			Reply    string `json:"reply"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, engine.WithEffect(err, engine.EffectNone))
			return
		}
		rec, won, err := ResolveHumanAsk(s.Store, r.PathValue("id"), req.Approved, req.Reply, "console")
		if err != nil {
			fail(w, err)
			return
		}
		write(w, 200, map[string]any{"ok": true, "won_cas": won, "ask": rec})
	}))
	mux.HandleFunc("POST /api/v1/human-gate", s.auth(func(w http.ResponseWriter, r *http.Request, p engine.Principal) {
		if !p.Admin {
			fail(w, engine.WithEffect(engine.ErrDenied, engine.EffectNone))
			return
		}
		var req struct {
			Op string `json:"op"`
		}
		if err := decode(w, r, &req); err != nil {
			fail(w, engine.WithEffect(err, engine.EffectNone))
			return
		}
		view, err := ControlHumanGate(s.Store, req.Op)
		respond(w, view, err)
	}))
}

func (s Server) humanAskViews(node string) ([]map[string]any, error) {
	asks, err := s.Store.PendingHumanAsks(node)
	if err != nil {
		return nil, err
	}
	views := make([]map[string]any, 0, len(asks))
	for _, a := range asks {
		item := map[string]any{
			"job_id":      a.JobID,
			"actor":       a.Actor,
			"node":        a.Node,
			"kind":        a.Kind,
			"prompt":      a.Prompt,
			"choices":     a.Choices,
			"allow_input": a.AllowInput,
			"created_at":  a.CreatedAt,
			"expires_at":  a.ExpiresAt,
			"state":       a.State,
		}
		if lease, ok := GetGlassLeaseForJob(a.JobID, s.Store); ok && lease.URL != "" {
			item["takeover_url"] = lease.URL
		}
		views = append(views, item)
	}
	return views, nil
}

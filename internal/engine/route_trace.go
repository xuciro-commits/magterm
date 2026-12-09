package engine

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type RouteTrace struct {
	mu         sync.Mutex
	next       uint64
	active     map[uint64]*RouteCall
	completed  []RouteCall
	nextSlot   int
	finished   uint64
	totals     RouteMetrics
	revision   uint64
	changed    chan struct{}
	finishHook func(RouteFinishEvent)
	checkpoint *routeCheckpoint
}

func (t *RouteTrace) Watch() (uint64, <-chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.changed == nil {
		t.changed = make(chan struct{})
	}
	return t.revision, t.changed
}
func (t *RouteTrace) bumpLocked() {
	t.revision++
	if t.changed != nil {
		close(t.changed)
		t.changed = nil
	}
}

type RouteCall struct {
	ID                      uint64   `json:"id"`
	Actor                   string   `json:"actor"`
	Node                    string   `json:"node"`
	Tool                    string   `json:"tool"`
	Phase                   string   `json:"phase"`
	Routed                  bool     `json:"routed"`
	Hops                    []string `json:"hops,omitempty"`
	Started                 int64    `json:"started"`
	RoutedAt                int64    `json:"routed_at,omitempty"`
	Ended                   int64    `json:"ended,omitempty"`
	Handle                  string   `json:"handle,omitempty"`
	ReturnState             string   `json:"return_state,omitempty"`
	ExitCode                *int     `json:"exit_code,omitempty"`
	WaitedMs                *int64   `json:"waited_ms,omitempty"`
	ArgumentBytes           int      `json:"argument_bytes,omitempty"`
	ResponseTextBytes       int      `json:"response_text_bytes,omitempty"`
	Discovery               bool     `json:"discovery,omitempty"`
	ResponseStructuredBytes int      `json:"response_structured_bytes,omitempty"`
	ResponseBinaryBytes     int      `json:"response_binary_bytes,omitempty"`
	ResponseLinkBytes       int      `json:"response_link_bytes,omitempty"`
	RPCErrorBytes           int      `json:"rpc_error_bytes,omitempty"`
	MeasurementIncomplete   bool     `json:"measurement_incomplete,omitempty"`
	DurationUs              int64    `json:"duration_us"`
	Kind                    string   `json:"kind,omitempty"`
	startedAt               time.Time
	workerID                string
	connScope               string
	identityConfirmed       bool
	capability              string
	operation               string
	errClass                string
	detail                  RouteDetail
}

func validTraceNode(node string) bool {
	if node == "local" {
		return true
	}
	parts := strings.Split(node, "/")
	if len(parts) > 2 {
		return false
	}
	for _, p := range parts {
		if !validRouteSeg(p) {
			return false
		}
	}
	return true
}

const (
	routeHistoryLimit = 256
	routePreviewBytes = 16 << 10
)

// Active invocations are never evicted by the bounded completed history.
func (t *RouteTrace) Begin(actor, node, tool string) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !validTraceNode(node) {
		node = "(invalid)"
	}
	t.next++
	if t.active == nil {
		t.active = make(map[uint64]*RouteCall)
	}
	now := time.Now()
	t.active[t.next] = &RouteCall{ID: t.next, Actor: actor, Node: node, Tool: tool, Phase: "received", Started: now.UnixMilli(), startedAt: now}
	t.bumpLocked()
	return t.next
}

// SetNode corrects the initial request hint when the dispatch resolves its scope.
func (t *RouteTrace) SetNode(id uint64, node string) {
	if !validTraceNode(node) {
		node = "(invalid)"
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.active[id]; r != nil && r.Node != node {
		r.Node = node
		t.bumpLocked()
	}
}

func (t *RouteTrace) Route(id uint64, hops ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.active[id]; r != nil {
		r.Routed = true
		r.Hops = append([]string(nil), hops...)
		r.RoutedAt = time.Now().UnixMilli()
		r.Phase = "routed"
		t.bumpLocked()
	}
}

type RouteCompletion struct {
	Failed                                                                           bool
	ArgumentBytes, TextBytes, StructuredBytes, BinaryBytes, LinkBytes, RPCErrorBytes int
	Discovery, MeasurementIncomplete                                                 bool
	Kind, Handle, ReturnState, ErrClass                                              string
	ExitCode                                                                         *int
	Response                                                                         string
	CaptureResponse                                                                  bool
}

// RouteFinishEvent is the minimal completion evidence shared with internal
// consumers. No raw request, response, command, environment or private mail
// is copied. Identity/handle values are scope anchors, not authorization.
type RouteFinishEvent struct {
	CallID                                                                                       uint64
	Actor, Node, Tool, Kind, Handle, WorkerID, ConnScope, Capability, Operation, ErrClass, State string
	Confirmed, Failed, MeasurementIncomplete                                                     bool
	Started, Ended, DurationUs, WaitedMs                                                         int64
	ArgumentBytes, TextBytes, StructuredBytes, BinaryBytes, LinkBytes, RPCErrorBytes             int
}

// SetFinishHook installs one internal, bounded, nonblocking completion consumer.
// Called after the trace lock is released. The consumer must tolerate concurrent
// invocation and out-of-order completion; it must not perform synchronous I/O.
func (t *RouteTrace) SetFinishHook(fn func(RouteFinishEvent)) {
	t.mu.Lock()
	t.finishHook = fn
	t.mu.Unlock()
}

func routeFinishEvent(r *RouteCall) RouteFinishEvent {
	e := RouteFinishEvent{
		CallID: r.ID, Actor: r.Actor, Node: r.Node, Tool: r.Tool, Kind: r.Kind, Handle: r.Handle,
		WorkerID: r.workerID, ConnScope: r.connScope, Capability: r.capability, Operation: r.operation,
		ErrClass: r.errClass, State: r.ReturnState, Confirmed: r.identityConfirmed,
		Failed: r.Phase == "failed", MeasurementIncomplete: r.MeasurementIncomplete,
		Started: r.Started, Ended: r.Ended, DurationUs: r.DurationUs,
		ArgumentBytes: r.ArgumentBytes, TextBytes: r.ResponseTextBytes,
		StructuredBytes: r.ResponseStructuredBytes, BinaryBytes: r.ResponseBinaryBytes,
		LinkBytes: r.ResponseLinkBytes, RPCErrorBytes: r.RPCErrorBytes,
	}
	if r.WaitedMs != nil {
		e.WaitedMs = *r.WaitedMs
	}
	return e
}

// Finish publishes final sizes, outcome and phase in one revision, exactly once.
func (t *RouteTrace) Finish(id uint64, c RouteCompletion) {
	t.mu.Lock()
	r := t.active[id]
	if r == nil {
		t.mu.Unlock()
		return
	}
	r.ArgumentBytes = c.ArgumentBytes
	r.ResponseTextBytes = c.TextBytes
	r.ResponseStructuredBytes = c.StructuredBytes
	r.ResponseBinaryBytes = c.BinaryBytes
	r.ResponseLinkBytes = c.LinkBytes
	r.RPCErrorBytes = c.RPCErrorBytes
	r.Discovery = c.Discovery
	r.Kind = c.Kind
	r.MeasurementIncomplete = c.MeasurementIncomplete
	if r.Handle == "" {
		r.Handle = c.Handle
	}
	if c.ReturnState != "" {
		r.ReturnState = c.ReturnState
	}
	if c.ExitCode != nil {
		v := *c.ExitCode
		r.ExitCode = &v
	}
	if c.ErrClass != "" {
		r.errClass = NormalizeAXErrClass(c.ErrClass)
	}
	if c.CaptureResponse {
		r.detail.Response, r.detail.ResponseTruncated = tracePreview(c.Response, routePreviewBytes)
	}
	r.Ended = time.Now().UnixMilli()
	r.DurationUs = time.Since(r.startedAt).Microseconds()
	r.startedAt = time.Time{}
	r.Phase = "returned"
	if c.Failed {
		r.Phase = "failed"
	}
	delete(t.active, id)
	t.finished++
	t.totals.add(*r)
	if t.checkpoint != nil && r.Handle != "" {
		t.checkpoint.add(*r)
	}
	if len(t.completed) < routeHistoryLimit {
		t.completed = append(t.completed, *r)
	} else {
		t.completed[t.nextSlot] = *r
		t.nextSlot = (t.nextSlot + 1) % routeHistoryLimit
	}
	t.bumpLocked()
	hook := t.finishHook
	var event RouteFinishEvent
	if hook != nil {
		event = routeFinishEvent(r)
	}
	t.mu.Unlock()
	if hook != nil {
		hook(event)
	}
}
func (t *RouteTrace) End(id uint64, failed bool) { t.Finish(id, RouteCompletion{Failed: failed}) }

// Metrics describe completed gateway invocations, not model reasoning or
// business-task success. A Store uses the bounded task checkpoint; a standalone
// trace exposes only its retained invocation window.
type RouteMetrics struct {
	Calls           uint64 `json:"calls"`
	Failed          uint64 `json:"failed"`
	Discover        uint64 `json:"discover"`
	Inspect         uint64 `json:"inspect"`
	Execute         uint64 `json:"execute"`
	Resume          uint64 `json:"resume"`
	Query           uint64 `json:"query"`
	Control         uint64 `json:"control"`
	Other           uint64 `json:"other"`
	ArgumentBytes   uint64 `json:"argument_bytes"`
	TextBytes       uint64 `json:"text_bytes"`
	StructuredBytes uint64 `json:"structured_bytes"`
	BinaryBytes     uint64 `json:"binary_bytes"`
	LinkBytes       uint64 `json:"link_bytes"`
	RPCErrorBytes   uint64 `json:"rpc_error_bytes"`
	DurationUs      uint64 `json:"duration_us"`
	WaitedMs        uint64 `json:"waited_ms"`
	Incomplete      uint64 `json:"incomplete"`
}

func (m *RouteMetrics) merge(v RouteMetrics) {
	m.Calls += v.Calls
	m.Failed += v.Failed
	m.Discover += v.Discover
	m.Inspect += v.Inspect
	m.Execute += v.Execute
	m.Resume += v.Resume
	m.Query += v.Query
	m.Control += v.Control
	m.Other += v.Other
	m.ArgumentBytes += v.ArgumentBytes
	m.TextBytes += v.TextBytes
	m.StructuredBytes += v.StructuredBytes
	m.BinaryBytes += v.BinaryBytes
	m.LinkBytes += v.LinkBytes
	m.RPCErrorBytes += v.RPCErrorBytes
	m.DurationUs += v.DurationUs
	m.WaitedMs += v.WaitedMs
	m.Incomplete += v.Incomplete
}

func (m *RouteMetrics) add(r RouteCall) {
	m.Calls++
	if r.Phase == "failed" {
		m.Failed++
	}
	switch r.Kind {
	case "discover":
		m.Discover++
	case "inspect":
		m.Inspect++
	case "execute":
		m.Execute++
	case "resume":
		m.Resume++
	case "query":
		m.Query++
	case "control":
		m.Control++
	default:
		m.Other++
	}
	m.ArgumentBytes += uint64(max(0, r.ArgumentBytes))
	m.TextBytes += uint64(max(0, r.ResponseTextBytes))
	m.StructuredBytes += uint64(max(0, r.ResponseStructuredBytes))
	m.BinaryBytes += uint64(max(0, r.ResponseBinaryBytes))
	m.LinkBytes += uint64(max(0, r.ResponseLinkBytes))
	m.RPCErrorBytes += uint64(max(0, r.RPCErrorBytes))
	m.DurationUs += uint64(max(0, r.DurationUs))
	if r.WaitedMs != nil {
		m.WaitedMs += uint64(max(0, *r.WaitedMs))
	}
	if r.MeasurementIncomplete {
		m.Incomplete++
	}
}

type RouteMetricsView struct {
	Scope string `json:"scope"`
	RouteCoverage
	Metrics    RouteMetrics             `json:"metrics"`
	Checkpoint *RouteCheckpointCoverage `json:"checkpoint,omitempty"`
	// Host usage and business outcomes are not inferred from gateway bytes.
	ModelTokens *uint64 `json:"model_tokens"`
	ModelTurns  *uint64 `json:"model_turns"`
	GoalSuccess *bool   `json:"goal_success"`
}

func (t *RouteTrace) Metrics() RouteMetricsView {
	t.mu.Lock()
	defer t.mu.Unlock()
	return RouteMetricsView{Scope: "gateway_process_lifetime", RouteCoverage: t.coverageLocked(), Metrics: t.totals}
}
func (t *RouteTrace) TaskMetrics(actor, node, handle string) RouteMetricsView {
	t.mu.Lock()
	v := RouteMetricsView{Scope: "retained_task_calls", RouteCoverage: t.coverageLocked()}
	if actor == "" || node == "" || handle == "" {
		t.mu.Unlock()
		return v
	}
	j := t.checkpoint
	for _, r := range t.completed {
		if r.Actor == actor && r.Node == node && r.Handle == handle {
			v.Metrics.add(r)
		}
	}
	t.mu.Unlock()
	if j != nil {
		m, cov, e := j.query(routeTaskKey{actor, node, handle})
		v.Checkpoint = &cov
		if e == nil {
			v.Scope = "task_checkpointed_calls"
			v.Metrics = m
		}
	}
	return v
}

type RouteCoverage struct {
	Started           uint64 `json:"started"`
	Completed         uint64 `json:"completed"`
	Active            int    `json:"active"`
	RetainedCompleted int    `json:"retained_completed"`
	EvictedCompleted  uint64 `json:"evicted_completed"`
}

func (t *RouteTrace) Coverage() RouteCoverage {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.coverageLocked()
}
func (t *RouteTrace) coverageLocked() RouteCoverage {
	return RouteCoverage{Started: t.next, Completed: t.finished, Active: len(t.active), RetainedCompleted: len(t.completed), EvictedCompleted: t.finished - uint64(len(t.completed))}
}
func (t *RouteTrace) snapshot(actor, node, handle, workerID string) []RouteCall {
	t.mu.Lock()
	size := 0
	if handle == "" && workerID == "" {
		size = len(t.completed) + len(t.active)
	}
	out := make([]RouteCall, 0, size)
	matches := func(r *RouteCall) bool {
		return (actor == "" || r.Actor == actor) && (node == "" || r.Node == node) &&
			(handle == "" || r.Handle == handle) && (workerID == "" || r.workerID == workerID)
	}
	for i := range t.completed {
		if r := &t.completed[i]; matches(r) {
			out = append(out, *r)
		}
	}
	for _, r := range t.active {
		if matches(r) {
			out = append(out, *r)
		}
	}
	t.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
func (t *RouteTrace) Snapshot() []RouteCall { return t.snapshot("", "", "", "") }
func (t *RouteTrace) SnapshotTask(actor, node, handle string) []RouteCall {
	if actor == "" || node == "" || handle == "" {
		return []RouteCall{}
	}
	return t.snapshot(actor, node, handle, "")
}

// SnapshotWorker returns calls bound to one worker of one actor. It reads only the
// workerID recorded by BindAXScope; unattributed calls are never matched.
func (t *RouteTrace) SnapshotWorker(actor, workerID string) []RouteCall {
	if actor == "" || workerID == "" {
		return []RouteCall{}
	}
	return t.snapshot(actor, "", "", workerID)
}
func (r RouteCall) Detail() RouteDetail { return r.detail }
func (r RouteCall) WorkerID() string    { return r.workerID }

type RouteDetail struct {
	Request           map[string]json.RawMessage `json:"request,omitempty"`
	Response          string                     `json:"response,omitempty"`
	ResponseTruncated bool                       `json:"response_truncated,omitempty"`
}

func tracePreview(v string, limit int) (string, bool) {
	if len(v) <= limit {
		return strings.ToValidUTF8(v, "�"), false
	}
	n := limit
	for n > 0 && !utf8.RuneStart(v[n]) {
		n--
	}
	// A substring would keep the complete original response alive in the ring.
	return strings.ToValidUTF8(strings.Clone(v[:n]), "�"), true
}
func (t *RouteTrace) Bind(id uint64, handle string) {
	if id == 0 || handle == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.active[id]; r != nil {
		r.Handle = handle
		t.bumpLocked()
		return
	}
}
func (t *RouteTrace) Request(id uint64, raw json.RawMessage) {
	var src map[string]json.RawMessage
	if json.Unmarshal(raw, &src) != nil {
		return
	}
	dst := map[string]json.RawMessage{}
	budget := routePreviewBytes
	for _, k := range []string{"node", "workspace", "cwd", "command", "argv", "action", "id", "request_id", "cursor", "stream", "encoding", "yield_ms", "wait_ms", "background", "pty", "keep_stdin", "timeout_s", "signal", "eof", "capability", "operation", "cols", "rows", "task", "done"} {
		v, ok := src[k]
		if !ok {
			continue
		}
		valid := false
		switch k {
		case "argv":
			var args []string
			valid = json.Unmarshal(v, &args) == nil
		case "cursor", "yield_ms", "wait_ms", "timeout_s", "cols", "rows":
			var n int64
			valid = json.Unmarshal(v, &n) == nil
		case "background", "pty", "keep_stdin", "eof":
			var flag bool
			valid = json.Unmarshal(v, &flag) == nil
		default:
			var x string
			valid = json.Unmarshal(v, &x) == nil
		}
		if !valid {
			dst[k] = json.RawMessage(`"[无效类型，未记录]"`)
			continue
		}
		if len(v) > 8192 || len(v) > budget {
			dst[k] = json.RawMessage(`"[内容过长，未保留]"`)
			continue
		}
		dst[k] = v
		budget -= len(v)
	}
	for _, k := range []string{"env", "stdin", "stdin_base64", "arguments"} {
		if _, ok := src[k]; ok {
			dst[k] = json.RawMessage(`"[未记录]"`)
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.active[id]; r != nil {
		r.detail.Request = dst
		t.bumpLocked()
		return
	}
}
func (t *RouteTrace) Response(id uint64, response string) {
	v, truncated := tracePreview(response, routePreviewBytes)
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.active[id]; r != nil {
		r.detail.Response = v
		r.detail.ResponseTruncated = truncated
		t.bumpLocked()
		return
	}
}
func (t *RouteTrace) Detail(id uint64) (RouteCall, RouteDetail, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.active[id]; r != nil {
		return *r, r.detail, true
	}
	for _, r := range t.completed {
		if r.ID == id {
			return r, r.detail, true
		}
	}
	return RouteCall{}, RouteDetail{}, false
}

func (t *RouteTrace) Waited(id uint64, ms int64) {
	if id == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.active[id]; r != nil {
		if r.WaitedMs != nil {
			ms += *r.WaitedMs
		}
		r.WaitedMs = &ms
		return
	}
}
func (t *RouteTrace) Outcome(id uint64, state string, exit *int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.active[id]; r != nil {
		r.ReturnState = state
		r.ExitCode = exit
		return
	}
}

func normalizeAXTool(tool string) string {
	switch strings.TrimSpace(tool) {
	case "exec", "session", "io", "jobs", "nodes":
		return strings.TrimSpace(tool)
	default:
		return "other"
	}
}

func normalizeAXCapability(capName string) string {
	c := strings.TrimSpace(capName)
	if c == "" {
		return ""
	}
	switch c {
	case "issue", "memo", "collab", "catalog", "feedback", "human", "glass", "cua-driver", "agent-browser":
		return c
	}
	if strings.HasPrefix(c, "mcp-") && len(c) <= 64 && validName.MatchString(strings.TrimPrefix(c, "mcp-")) {
		return c
	}
	return "unknown"
}

func normalizeAXOperation(op string) string {
	v := strings.TrimSpace(op)
	if v == "" {
		return ""
	}
	switch v {
	case "open", "exec", "resize", "list", "close",
		"discover", "search", "inspect", "describe", "help",
		"mcp/list", "mcp/tools", "mcp/describe",
		"skills/list", "skills/get", "skills/read",
		"checkin", "board", "send", "reply", "ack", "inbox", "wait", "wake", "withdraw", "done", "self", "continuity", "add", "get", "update",
		"submit", "ask", "confirm", "handoff", "status", "cancel", "protocol":
		return v
	default:
		return "other"
	}
}

func NormalizeAXErrClass(errClass string) string {
	switch strings.TrimSpace(errClass) {
	case "ok", "denied", "not_found", "invalid_arg", "conflict", "workspace_bounds", "rate_limited", "capacity", "timeout", "exec_nonzero", "internal":
		return strings.TrimSpace(errClass)
	default:
		return "internal"
	}
}

func (t *RouteTrace) BindAXScope(id uint64, workerID, connScope string, confirmed bool, capability, operation string) {
	if id == 0 {
		return
	}
	wID := strings.TrimSpace(workerID)
	cScope := sanitizeSessionKey(connScope)
	capClean := normalizeAXCapability(capability)
	opClean := normalizeAXOperation(operation)
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.active[id]; r != nil {
		r.workerID = wID
		r.connScope = cScope
		r.identityConfirmed = confirmed
		r.capability = capClean
		r.operation = opClean
		return
	}
}

func (t *RouteTrace) SetAXErrClass(id uint64, errClass string) {
	if id == 0 {
		return
	}
	clean := NormalizeAXErrClass(errClass)
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.active[id]; r != nil {
		r.errClass = clean
		return
	}
}

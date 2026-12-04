package engine

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// RouteTrace exposes a metadata-only routing feed. Details are isolated from that feed. IDs are unique for this daemon's lifetime.
// Payload previews are bounded, memory-only and separate from the metadata feed.
type RouteTrace struct {
	mu   sync.Mutex
	next uint64
	rows []RouteCall
}

type RouteCall struct {
	ID                uint64   `json:"id"`
	Actor             string   `json:"actor"`
	Node              string   `json:"node"`
	Tool              string   `json:"tool"`
	Phase             string   `json:"phase"`
	Routed            bool     `json:"routed"`
	Hops              []string `json:"hops,omitempty"`
	Started           int64    `json:"started"`
	RoutedAt          int64    `json:"routed_at,omitempty"`
	Ended             int64    `json:"ended,omitempty"`
	Handle            string   `json:"handle,omitempty"`
	ReturnState       string   `json:"return_state,omitempty"`
	ExitCode          *int     `json:"exit_code,omitempty"`
	WaitedMs          *int64   `json:"waited_ms,omitempty"`
	workerID          string
	connScope         string
	identityConfirmed bool
	capability        string
	operation         string
	errClass          string
	detail            RouteDetail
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
func (t *RouteTrace) Begin(actor, node, tool string) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !validTraceNode(node) {
		node = "(invalid)"
	}
	t.next++
	if len(t.rows) >= 256 {
		copy(t.rows, t.rows[1:])
		t.rows = t.rows[:255]
	}
	t.rows = append(t.rows, RouteCall{ID: t.next, Actor: actor, Node: node, Tool: tool, Phase: "received", Started: time.Now().UnixMilli()})
	return t.next
}
func (t *RouteTrace) Route(id uint64, hops ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			t.rows[i].Routed = true
			t.rows[i].Hops = append([]string(nil), hops...)
			t.rows[i].RoutedAt = time.Now().UnixMilli()
			t.rows[i].Phase = "routed"
			return
		}
	}
}
func (t *RouteTrace) End(id uint64, failed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			t.rows[i].Ended = time.Now().UnixMilli()
			t.rows[i].Phase = "returned"
			if failed {
				t.rows[i].Phase = "failed"
			}
			return
		}
	}
}
func (t *RouteTrace) Snapshot() []RouteCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]RouteCall{}, t.rows...)
}

// RouteDetail is available only through the administrator's explicit detail view.
// Never copies environment, stdin, arbitrary capability arguments or binary payloads.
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
	return strings.ToValidUTF8(v[:n], "�"), true
}
func (t *RouteTrace) Bind(id uint64, handle string) {
	if id == 0 || handle == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			t.rows[i].Handle = handle
			return
		}
	}
}
func (t *RouteTrace) Request(id uint64, raw json.RawMessage) {
	var src map[string]json.RawMessage
	if json.Unmarshal(raw, &src) != nil {
		return
	}
	dst := map[string]json.RawMessage{}
	budget := 16384
	for _, k := range []string{"node", "workspace", "cwd", "command", "argv", "action", "id", "request_id", "cursor", "stream", "encoding", "yield_ms", "wait_ms", "background", "pty", "keep_stdin", "timeout_s", "signal", "eof", "capability", "operation", "cols", "rows"} {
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
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			t.rows[i].detail.Request = dst
			return
		}
	}
}
func (t *RouteTrace) Response(id uint64, response string) {
	v, truncated := tracePreview(response, 16384)
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			t.rows[i].detail.Response = v
			t.rows[i].detail.ResponseTruncated = truncated
			return
		}
	}
}
func (t *RouteTrace) Detail(id uint64) (RouteCall, RouteDetail, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			r := t.rows[i]
			return r, r.detail, true
		}
	}
	return RouteCall{}, RouteDetail{}, false
}

// Waited records measured local wait, not network latency or total job life.
func (t *RouteTrace) Waited(id uint64, ms int64) {
	if id == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			if t.rows[i].WaitedMs != nil {
				ms += *t.rows[i].WaitedMs
			}
			t.rows[i].WaitedMs = &ms
			return
		}
	}
}
func (t *RouteTrace) Outcome(id uint64, state string, exit *int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			t.rows[i].ReturnState = state
			t.rows[i].ExitCode = exit
			return
		}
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
	case "collab", "catalog", "feedback", "human", "glass", "cua-driver", "agent-browser":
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
		"checkin", "board", "send", "reply", "ack", "inbox", "wait", "wake", "withdraw", "done", "self",
		"submit", "ask", "status", "cancel":
		return v
	default:
		return "other"
	}
}

// NormalizeAXErrClass maps arbitrary internal error classifications onto a fixed,
// payload-free allowlist so raw error messages never enter AX trace metadata.
func NormalizeAXErrClass(errClass string) string {
	switch strings.TrimSpace(errClass) {
	case "ok", "denied", "not_found", "invalid_arg", "conflict", "workspace_bounds", "rate_limited", "capacity", "timeout", "exec_nonzero", "internal":
		return strings.TrimSpace(errClass)
	default:
		return "internal"
	}
}

// BindAXScope attaches post-authentication conversation scope and allowlisted
// capability/operation metadata to private fields on RouteCall without exposing
// connection secrets in public topology JSON.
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
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			t.rows[i].workerID = wID
			t.rows[i].connScope = cScope
			t.rows[i].identityConfirmed = confirmed
			t.rows[i].capability = capClean
			t.rows[i].operation = opClean
			return
		}
	}
}

func (t *RouteTrace) SetAXErrClass(id uint64, errClass string) {
	if id == 0 {
		return
	}
	clean := NormalizeAXErrClass(errClass)
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.rows) - 1; i >= 0; i-- {
		if t.rows[i].ID == id {
			t.rows[i].errClass = clean
			return
		}
	}
}

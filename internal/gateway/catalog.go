package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

// Catalog is a read-only projection of existing authorization and discovery
// sources. It does not register capabilities, run jobs, or maintain a second
// grant database.
const catalogEntryHint = `nodes(action="search",query="...") or exec(capability="catalog",operation="search",arguments={"query":"..."})`
const catalogInstructions = "exec executes commands; session manages PTY; io resumes jobs; jobs lists tasks; nodes lists nodes. Discover tools, skills and help with " + catalogEntryHint + ". Use returned conversation handle only in this chat when supported. Known operations can be called directly."
const catalogPageBudget = 4096

type catalogRequest struct {
	Action    string `json:"action"`
	Query     string `json:"query,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Node      string `json:"node,omitempty"`
	ID        string `json:"id,omitempty"`
	Operation string `json:"operation,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
}

type catalogItem struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	Summary string `json:"summary,omitempty"`
	Node    string `json:"node,omitempty"`
	State   string `json:"state,omitempty"`
	// Search terms aren't disclosed or used as instructions.
	terms    string
	revision int64
}

type catalogPage struct {
	Items      []catalogItem  `json:"items"`
	Counts     map[string]int `json:"counts"`
	Coverage   string         `json:"coverage"`
	Unexpanded int            `json:"unexpanded_servers,omitempty"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

func catalogShort(s string, n int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return string(r)
}

func catalogID(kind string, parts ...string) string {
	var out []string
	for _, p := range parts {
		out = append(out, url.QueryEscape(p))
	}
	return kind + ":" + strings.Join(out, ":")
}

func catalogParts(id, kind string, n int) ([]string, error) {
	p := strings.Split(id, ":")
	if len(p) != n+1 || p[0] != kind {
		return nil, engine.ErrNotFound
	}
	out := make([]string, n)
	for i := range out {
		v, e := url.QueryUnescape(p[i+1])
		if e != nil || v == "" {
			return nil, engine.ErrNotFound
		}
		out[i] = v
	}
	if catalogID(kind, out...) != id {
		return nil, engine.ErrNotFound
	}
	return out, nil
}

func validateCatalogExec(v ExecArgs) error {
	if v.Command != "" || len(v.Argv) > 0 || v.PTY || v.KeepStdin || v.Stdin != "" || v.StdinBase64 != "" || v.Cwd != "" || len(v.Env) > 0 || v.Workspace != "" || v.Background || v.Encoding != "" || v.Task != "" || v.Done != "" {
		return engine.WithEffect(errors.New(`catalog is a read-only query; use operation and arguments. Register work separately: exec(capability="collab",operation="checkin",arguments={"role":"..."})`), engine.EffectNone)
	}
	return nil
}

var catalogHelp = []struct{ key, title, terms, example string }{
	{"memo.add", "Capture a memo / 记录随身备忘", "memo backlog idea ops followup bug research 需求 收件箱 待办 备忘 灵感 运维 记录", `exec(capability="memo",operation="add",request_id="unique-id",arguments={"title":"...","body":"...","kind":"idea|ops|followup|bug|research","node":"...","cwd":"...","when_hint":"..."}) — only title required; capture is not task execution. Keep the same request_id for retry.`},
	{"memo.list", "Find saved memos / 查询备忘", "memo backlog list search 收件箱 待办 查询 备忘", `exec(capability="memo",operation="list",arguments={"status":"active","query":"...","node":"...","workspace":"...","limit":10}) — summaries, bounded pagination via before_seq; get full body using memo/get.`},
	{"memo.get", "Read a memo / 查看备忘详情", "memo get detail 备忘 详情", `exec(capability="memo",operation="get",arguments={"id":"mm_..."})`},
	{"memo.update", "Update or archive a memo / 修改归档备忘", "memo update archive reopen triage 修改 归档 备忘", `exec(capability="memo",operation="update",arguments={"id":"mm_...","status":"triaged|archived|open","title":"...","body":"..."}) — send only changed fields.`},
	{"memo.done", "Finish a memo / 备忘结项", "memo done complete 完成 结项 待办 备忘", `exec(capability="memo",operation="done",arguments={"id":"mm_...","resolution":"verified result"}) — mark completed only after actual work; no dispatch.`},

	{"update.diagnostics", "Diagnose update / 升级故障现场", "update upgrade failed rollback diagnostics 更新 升级 失败 回滚 诊断", `On an authorized local shell: magterm update-diagnostics. Owner HTTP: GET /api/v1/update/diagnostics. Records persist across daemon restarts; never bypass platform signature checks.`},

	{"feedback.submit", "Report actual friction / 反馈体验摩擦", "feedback friction observation 反馈 摩擦 体验", `exec(capability="feedback",operation="submit",arguments={"body":"实际遇到的问题"}) — optional; omit secrets and private business data; no task creation.`},
	{"collab.self", "Recover own context / 查询自身状态", "self context identity recover recovery continuity branch compaction completed receipts 自身 恢复 状态 连续性 分支 压缩 已完成", `nodes(action="inspect",id="self") or exec(capability="collab",operation="self") — read-only, no mail consumption. Shows active work and up to five recent terminal execution receipts; verify external state before repeating actions.`},

	{"collab.continuity", "Recover predecessor work / 接续前任工作", "continuity predecessor successor branch recover handoff 连续性 接续 前任 分支 回退", `exec(capability="collab",operation="continuity") — owner-bound read-only evidence; no identity, mailbox or permission transfer.`},

	{"collab.done", "Finish a task / 交班", "done finish handoff 完工 交班", `exec(capability="collab",operation="done",arguments={"summary":"..."})`},
	{"collab.withdraw", "Withdraw a queued message / 撤回消息", "withdraw recall 撤回 消息", `exec(capability="collab",operation="withdraw",arguments={"message_id":"MESSAGE_ID"})`},
	{"job.resume", "Resume a running job / 续读任务", "job cursor io background 后台 进度 续读", `io(node="ORIGINAL_NODE",id="JOB_ID",cursor=NEXT_CURSOR)`},
	{"collab.reply", "Reply to a message / 回复消息", "mail reply message 消息 回复 回信", `exec(capability="collab",operation="reply",arguments={"reply_to":"MESSAGE_ID","body":"..."})`},
	{"collab.checkin", "Describe current task / 登记任务", "checkin onboarding 入职 工牌 登记", `exec(capability="collab",operation="checkin",arguments={"role":"..."})`},
	{"collab.wake", "Request wake / 请求唤醒", "wake activate 唤醒 激活", `exec(capability="collab",operation="wake",arguments={"worker":"WORKER_ID","message_id":"MESSAGE_ID"}) — request only; not proof that the host resumed.`},
	{"collab.wait", "Wait for a message / 等待消息", "wait listen standby 监听 等待 回信", `exec(capability="collab",operation="wait",arguments={},yield_ms=12000) — bounded; renew only if the host can receive independent tool results and you still want to listen.`},
	{"collab.ack", "Acknowledge delivery / 确认收到", "ack receipt 确认 收到", `exec(capability="collab",operation="ack",arguments={"message_ids":["MESSAGE_ID"]}) — receipt only, not task acceptance.`},
	{"collab.board", "See coworkers / 查看工牌", "board coworkers agents 工牌 同伴 在岗", `exec(capability="collab",operation="board",arguments={})`},
	{"collab.send", "Send a message / 发消息", "send message question task review note 发信 发消息 提问", `exec(capability="collab",operation="send",arguments={"to":"WORKER_ID","kind":"note","body":"..."}) — note: FYI; question/task/review: reply expected; ACK is receipt only.`},
	{"collab.multito", "Send to selected coworkers / 多人 @ 指定会话", "多人@ 多人 at 多艾特 指定多人 多选 multiple recipients mention multi recipient to_workers", `exec(capability="collab",operation="send",request_id="unique-id",arguments={"to_workers":["chatgpt#1","gemini#1"],"kind":"note","body":"..."}) — exact worker IDs from board, max 16 distinct recipients, one atomic send, independent message IDs and receipts. Do not combine to or reply_to. Reuse request_id only for the same intended send.`},
	{"collab.broadcast", "Broadcast to eligible coworkers / 在岗广播", "broadcast all group multicast 多人 群发 广播 全员", `exec(capability="collab",operation="send",arguments={"to":"*","kind":"note","body":"..."}) — all eligible current coworkers, independent delivery and ACK. Use to="cwd:/absolute/path" for a directory-scoped broadcast. For selected workers, inspect collab.multito; for one recipient, use its worker ID. Sending does not prove receipt.`},
	{"collab.inbox", "Read pending messages / 领取消息", "mail inbox unread 信箱 未读 收信", `exec(capability="collab",operation="inbox",arguments={})`},
}

func catalogLocal(s *engine.Store, p engine.Principal, node string) ([]catalogItem, error) {
	if p.Delegated {
		return nil, engine.ErrDenied
	}
	fresh, e := s.CurrentPrincipal(p)
	if e != nil {
		return nil, e
	}
	allowed := func(n string) bool { return (node == "" || node == n) && p.AllowsNode(n) && fresh.AllowsNode(n) }
	out := []catalogItem{}
	caps, e := capabilityViews(s, fresh)
	if e != nil {
		return nil, e
	}
	collab := false
	for _, v := range caps {
		if !v.Enabled || !v.ShellAllowed || !allowed(v.Node) || (v.ID == "cua-driver" && !v.ProxyAllowed) {
			continue
		}
		if v.ID == "collab" {
			collab = true
		}
		terms := map[string]string{"agent-browser": "web browser 浏览器 网页 网站 表单", "cua-driver": "desktop window screenshot click 桌面 窗口 截图 软件", "human": "owner confirm ask 人工 确认 验证码", "glass": "screen takeover remote 屏幕 接管 远程", "collab": "message peer collaboration 消息 协作 回复"}[v.ID]
		out = append(out, catalogItem{Kind: "builtin", ID: catalogID("builtin", v.Node, v.ID), Title: catalogShort(v.Descriptor.Name, 80), Summary: catalogShort(v.Descriptor.Description, 120), Node: v.Node, State: v.State, terms: v.ID + " " + terms})
	}
	all, e := s.MCPServers(engine.Admin)
	if e != nil {
		return nil, e
	}
	for _, v := range all {
		if !allowed(v.Node) {
			continue
		}
		if _, e = mcpServerAccess(s, fresh, v.ID); e != nil {
			continue
		}
		out = append(out, catalogItem{Kind: "mcp", ID: catalogID("mcp", v.ID), Title: catalogShort(v.Name, 80), Summary: "Inspect to discover tools / 展开工具", Node: v.Node, State: "unexpanded", terms: v.ID + " " + v.Name, revision: v.Revision})
	}
	skills, e := s.SkillViews(fresh)
	if e != nil {
		return nil, e
	}
	if node == "" {
		for _, v := range skills {
			if v.Enabled {
				out = append(out, catalogItem{Kind: "skill", ID: catalogID("skill", v.Entry.URI), Title: catalogShort(asString(v.Entry.Frontmatter["name"]), 80), Summary: catalogShort(asString(v.Entry.Frontmatter["description"]), 120), terms: asString(v.Entry.Frontmatter["description"])})
			}
		}
		for _, v := range catalogHelp {
			if !strings.HasPrefix(v.key, "collab.") || collab {
				out = append(out, catalogItem{Kind: "help", ID: v.key, Title: v.title, terms: v.terms})
			}
		}
	}
	return out, nil
}

// Small deterministic lexical ranker; no model, embeddings or hidden intent
// inference. Contiguous Han text gets bigram matching as well as whole phrases.
func catalogScore(q string, v catalogItem) int {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return 1
	}
	title := strings.ToLower(v.Title + " " + v.ID)
	all := title + " " + strings.ToLower(v.Summary+" "+v.terms)
	if q == strings.ToLower(v.Title) || q == strings.ToLower(v.ID) {
		return 1000
	}
	score := 0
	if strings.Contains(title, q) {
		score += 100
	} else if strings.Contains(all, q) {
		score += 60
	}
	terms := strings.FieldsFunc(q, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) })
	seen := map[string]bool{}
	for _, term := range terms {
		rr := []rune(term)
		parts := []string{term}
		for i := 0; i+1 < len(rr); i++ {
			if unicode.Is(unicode.Han, rr[i]) && unicode.Is(unicode.Han, rr[i+1]) {
				parts = append(parts, string(rr[i:i+2]))
			}
		}
		for _, x := range parts {
			if seen[x] {
				continue
			}
			seen[x] = true
			if strings.Contains(title, x) {
				score += 12
			} else if strings.Contains(all, x) {
				score += 4
			}
		}
	}
	return score
}

func catalogRank(items []catalogItem, q string) []catalogItem {
	out := []catalogItem{}
	scores := map[string]int{}
	for _, v := range items {
		if n := catalogScore(q, v); n > 0 {
			scores[v.ID] = n
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if scores[a.ID] != scores[b.ID] {
			return scores[a.ID] > scores[b.ID]
		}
		return a.ID < b.ID
	})
	return out
}

func catalogProbe(ctx context.Context, s *engine.Store, p engine.Principal, server catalogItem) ([]catalogItem, bool) {
	parts, e := catalogParts(server.ID, "mcp", 1)
	if e != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out := []catalogItem{}
	complete := false
	e = withMCPServer(ctx, s, p, parts[0], func(c context.Context, cs *mcp.ClientSession) error {
		cursor := ""
		for page := 0; page < 2; page++ {
			r, e := cs.ListTools(c, &mcp.ListToolsParams{Cursor: cursor})
			if e != nil {
				return e
			}
			for _, t := range r.Tools {
				if len(out) >= 128 {
					return nil
				}
				out = append(out, catalogItem{Kind: "tool", ID: catalogID("tool", parts[0], t.Name), Title: catalogShort(t.Name, 80), Summary: catalogShort(t.Description, 120), Node: server.Node, terms: server.Title + " " + catalogShort(t.Description, 512), revision: server.revision})
			}
			if r.NextCursor == "" {
				complete = true
				return nil
			}
			if r.NextCursor == cursor {
				return errors.New("upstream cursor did not advance")
			}
			cursor = r.NextCursor
		}
		return nil
	})
	if e != nil {
		return nil, false
	}
	// The actual access may change during a slow listTools call.
	if live, e := mcpServerAccess(s, p, parts[0]); e != nil || live.Revision != server.revision || live.Node != server.Node {
		return nil, false
	}
	return out, complete
}

func catalogSearch(ctx context.Context, s *engine.Store, p engine.Principal, r catalogRequest) (ToolReply, error) {
	if len(r.Query) > 512 || len(r.Cursor) > 128 || r.Limit < 0 || r.Limit > 20 {
		return ToolReply{}, errors.New("invalid catalog query, limit or cursor")
	}
	switch r.Kind {
	case "", "builtin", "mcp", "tool", "skill", "help":
	default:
		return ToolReply{}, errors.New("unknown catalog kind")
	}
	items, e := catalogLocal(s, p, r.Node)
	if e != nil {
		return ToolReply{}, e
	}
	servers := []catalogItem{}
	for _, v := range items {
		if v.Kind == "mcp" {
			servers = append(servers, v)
		}
	}
	expanded := map[string]int64{}
	// Explicit search only, no startup/background scan. Unseen servers remain
	// discoverable via the server list even when their tools aren't indexed.
	if strings.TrimSpace(r.Query) != "" && (r.Kind == "" || r.Kind == "tool") {
		ranked := append([]catalogItem{}, servers...)
		sort.Slice(ranked, func(i, j int) bool {
			a, b := catalogScore(r.Query, ranked[i]), catalogScore(r.Query, ranked[j])
			if a != b {
				return a > b
			}
			return ranked[i].ID < ranked[j].ID
		})
		probeCtx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
		defer cancel()
		for i, v := range ranked {
			if i >= 2 || probeCtx.Err() != nil {
				break
			}
			tools, complete := catalogProbe(probeCtx, s, p, v)
			items = append(items, tools...)
			if complete {
				expanded[v.ID] = v.revision
			}
		}
	}
	// No cache yet: measure first. Recheck current local grants after probing;
	// discard stale entries (including tools of revoked servers).
	current, e := catalogLocal(s, p, r.Node)
	if e != nil {
		return ToolReply{}, e
	}
	allowed := map[string]catalogItem{}
	unexpanded := 0
	for _, v := range current {
		allowed[v.ID] = v
		if v.Kind == "mcp" {
			if rev, ok := expanded[v.ID]; !ok || rev != v.revision {
				unexpanded++
			}
		}
	}
	for _, v := range items {
		if v.Kind == "tool" {
			a, e := catalogParts(v.ID, "tool", 2)
			if e != nil {
				continue
			}
			if server, ok := allowed[catalogID("mcp", a[0])]; ok && server.revision == v.revision && server.Node == v.Node {
				current = append(current, v)
			}
		}
	}
	// Deduplicate upstream names and keep the stable first item.
	seen := map[string]bool{}
	counts := map[string]int{}
	filtered := []catalogItem{}
	for _, v := range current {
		if seen[v.ID] {
			continue
		}
		seen[v.ID] = true
		counts[v.Kind]++
		if r.Kind == "" || v.Kind == r.Kind {
			filtered = append(filtered, v)
		}
	}
	ranked := catalogRank(filtered, r.Query)
	coverage := "complete"
	if unexpanded > 0 && (r.Kind == "" || r.Kind == "tool") {
		coverage = "partial"
	}
	page, e := catalogPaginate(r, ranked, counts, coverage, unexpanded)
	if e != nil {
		return ToolReply{}, e
	}
	b, _ := json.Marshal(page)
	// One representation only: text is visible to old hosts, and can be parsed
	// by newer ones. Do not duplicate all candidates in structuredContent.
	return ToolReply{Text: string(b) + "\nInspect a result: exec(capability=\"catalog\",operation=\"inspect\",arguments={\"id\":\"RESULT_ID\"}); for unseen tools browse the server or change query."}, nil
}

func catalogPaginate(r catalogRequest, ranked []catalogItem, counts map[string]int, coverage string, unexpanded int) (catalogPage, error) {
	p := catalogPage{Items: []catalogItem{}, Counts: counts, Coverage: coverage, Unexpanded: unexpanded}
	// Bind to the exact authorized result set and query; no server-side cursor
	// state and no opaque cursor can grant access to an item.
	raw, _ := json.Marshal([]any{r.Query, r.Kind, r.Node, ranked, counts, coverage, unexpanded})
	sum := sha256.Sum256(raw)
	prefix := hex.EncodeToString(sum[:12])
	offset := 0
	if r.Cursor != "" {
		a, b, ok := strings.Cut(r.Cursor, ".")
		n, e := strconv.Atoi(b)
		if !ok || a != prefix || e != nil || n < 0 || n >= len(ranked) {
			return p, errors.New("catalog changed or invalid cursor; repeat search")
		}
		offset = n
	}
	limit := r.Limit
	if limit == 0 {
		limit = 5
		if r.Query == "" && len(ranked) <= 15 {
			limit = 15
		}
	}
	for i := offset; i < len(ranked) && len(p.Items) < limit; i++ {
		v := ranked[i]
		p.Items = append(p.Items, v)
		p.NextCursor = ""
		if i+1 < len(ranked) {
			p.NextCursor = prefix + "." + strconv.Itoa(i+1)
		}
		b, _ := json.Marshal(p)
		if len(b) > catalogPageBudget-220 {
			p.Items = p.Items[:len(p.Items)-1]
			if len(p.Items) == 0 {
				return p, errors.New("catalog item exceeds page budget; inspect exact capability")
			}
			p.NextCursor = prefix + "." + strconv.Itoa(i)
			break
		}
	}
	return p, nil
}

func catalogInspect(ctx context.Context, s *engine.Store, p engine.Principal, r catalogRequest) (ToolReply, error) {
	if len(r.ID) == 0 || len(r.ID) > 2048 || !utf8.ValidString(r.ID) {
		return ToolReply{}, errors.New("invalid catalog id")
	}
	current, e := catalogLocal(s, p, r.Node)
	if e != nil {
		return ToolReply{}, e
	}
	if strings.HasPrefix(r.ID, "tool:") {
		parts, e := catalogParts(r.ID, "tool", 2)
		if e != nil {
			return ToolReply{}, e
		}
		for _, v := range current {
			if v.ID == catalogID("mcp", parts[0]) {
				rep, e := mcpLibraryDispatch(ctx, s, p, NodesArgs{Action: "mcp/describe", Capability: parts[0], Node: v.Node, Operation: parts[1]})
				if e != nil {
					return ToolReply{}, e
				}
				if live, e := mcpServerAccess(s, p, parts[0]); e != nil || live.Revision != v.revision || live.Node != v.Node {
					return ToolReply{}, engine.ErrDenied
				}
				rep.Text += fmt.Sprintf("\nInvoke: exec(node=%q,capability=%q,operation=%q,arguments={...})", v.Node, parts[0], parts[1])
				// The exact schema is already in the text; don't duplicate it.
				rep.Structured = nil
				return rep, nil
			}
		}
		return ToolReply{}, engine.ErrNotFound
	}
	for _, v := range current {
		if v.ID != r.ID {
			continue
		}
		switch v.Kind {
		case "help":
			for _, h := range catalogHelp {
				if h.key == v.ID {
					return ToolReply{Text: h.example}, nil
				}
			}
		case "mcp":
			a, e := catalogParts(v.ID, "mcp", 1)
			if e != nil {
				return ToolReply{}, e
			}
			return catalogInspectServer(ctx, s, p, v, a[0], r)
		case "builtin":
			a, e := catalogParts(v.ID, "builtin", 2)
			if e != nil {
				return ToolReply{}, e
			}
			return discoverCapabilities(ctx, s, p, NodesArgs{Action: "describe", Node: a[0], Capability: a[1], Operation: r.Operation})
		case "skill":
			a, e := catalogParts(v.ID, "skill", 1)
			if e != nil {
				return ToolReply{}, e
			}
			return ToolReply{Text: fmt.Sprintf("%s\nRead: nodes(action=\"skills/read\",uri=%q)", v.Summary, a[0])}, nil
		}
	}
	return ToolReply{}, engine.ErrNotFound
}

// Inspect one server without flooding the model with an unbounded upstream page.
type catalogServerCursor struct {
	Upstream string `json:"upstream,omitempty"`
	Offset   int    `json:"offset,omitempty"`
	Digest   string `json:"digest,omitempty"`
}

func catalogInspectServer(ctx context.Context, s *engine.Store, p engine.Principal, v catalogItem, id string, r catalogRequest) (ToolReply, error) {
	if r.Limit < 0 || r.Limit > 20 || len(r.Cursor) > 8192 {
		return ToolReply{}, errors.New("invalid server inspect limit or cursor")
	}
	var c catalogServerCursor
	if r.Cursor != "" {
		b, e := base64.RawURLEncoding.DecodeString(r.Cursor)
		if e != nil || json.Unmarshal(b, &c) != nil || c.Offset < 0 {
			return ToolReply{}, errors.New("invalid server cursor")
		}
	}
	// Use the existing MCP session and authorization checks. No job is created.
	var items []catalogItem
	var next string
	ctx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
	defer cancel()
	e := withMCPServer(ctx, s, p, id, func(ctx context.Context, cs *mcp.ClientSession) error {
		page, e := cs.ListTools(ctx, &mcp.ListToolsParams{Cursor: c.Upstream})
		if e != nil {
			return e
		}
		items = make([]catalogItem, 0, len(page.Tools))
		for _, t := range page.Tools {
			items = append(items, catalogItem{Kind: "tool", ID: catalogID("tool", id, t.Name), Title: catalogShort(t.Name, 80), Summary: catalogShort(t.Description, 120), Node: v.Node})
		}
		next = page.NextCursor
		return nil
	})
	if e != nil {
		return ToolReply{}, e
	}
	if live, e := mcpServerAccess(s, p, id); e != nil || live.Revision != v.revision || live.Node != v.Node {
		return ToolReply{}, engine.ErrDenied
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	raw, _ := json.Marshal([]any{id, v.revision, c.Upstream, items, next})
	h := sha256.Sum256(raw)
	digest := hex.EncodeToString(h[:12])
	if (c.Digest != "" && c.Digest != digest) || (c.Offset > 0 && c.Offset >= len(items)) {
		return ToolReply{}, errors.New("upstream catalog changed; restart inspect")
	}
	limit := r.Limit
	if limit == 0 {
		limit = 5
	}
	pge := catalogPage{Items: []catalogItem{}, Counts: map[string]int{"tool": len(items)}, Coverage: "partial"}
	encode := func(c catalogServerCursor) string {
		b, _ := json.Marshal(c)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	for i := c.Offset; i < len(items) && len(pge.Items) < limit; i++ {
		pge.Items = append(pge.Items, items[i])
		if i+1 < len(items) {
			pge.NextCursor = encode(catalogServerCursor{Upstream: c.Upstream, Offset: i + 1, Digest: digest})
		} else if next != "" && next != c.Upstream {
			pge.NextCursor = encode(catalogServerCursor{Upstream: next})
		} else {
			pge.NextCursor = ""
			pge.Coverage = "complete"
		}
		b, _ := json.Marshal(pge)
		if len(b) > catalogPageBudget-220 {
			pge.Items = pge.Items[:len(pge.Items)-1]
			if len(pge.Items) == 0 {
				return ToolReply{}, errors.New("tool item or upstream cursor exceeds budget; use legacy mcp/tools")
			}
			pge.NextCursor = encode(catalogServerCursor{Upstream: c.Upstream, Offset: i, Digest: digest})
			pge.Coverage = "partial"
			break
		}
	}
	if len(items) == 0 {
		if next != "" && next != c.Upstream {
			pge.NextCursor = encode(catalogServerCursor{Upstream: next})
		} else {
			pge.Coverage = "complete"
		}
	}
	if next != "" && next == c.Upstream && pge.NextCursor == "" {
		return ToolReply{}, errors.New("upstream cursor did not advance")
	}
	b, _ := json.Marshal(pge)
	if len(b) > catalogPageBudget-220 {
		return ToolReply{}, errors.New("upstream cursor exceeds budget; use legacy mcp/tools")
	}
	return ToolReply{Text: string(b) + "\nInspect tool ID for exact schema; repeat this server inspect with next_cursor to continue."}, nil
}

func catalogDispatch(ctx context.Context, s *engine.Store, p engine.Principal, r catalogRequest) (ToolReply, error) {
	var rep ToolReply
	var err error
	switch r.Action {
	case "search":
		rep, err = catalogSearch(ctx, s, p, r)
	case "inspect":
		rep, err = catalogInspect(ctx, s, p, r)
	default:
		return ToolReply{}, errors.New("catalog supports search and inspect")
	}
	if err != nil {
		if r.Action == "inspect" && errors.Is(err, engine.ErrNotFound) {
			err = fmt.Errorf("%w\n[ax.help] Search again and use the exact returned result ID: %s", err, catalogEntryHint)
		}
		return ToolReply{}, engine.WithEffect(err, engine.EffectNone)
	}
	// Keep the gateway identity/control status separate from JSON and guides.
	rep.Text = "state=ok op=catalog/" + r.Action + "\n" + rep.Text
	return rep, nil
}

func catalogSummary(s *engine.Store, p engine.Principal) string {
	items, e := catalogLocal(s, p, "")
	if e != nil {
		return "Catalog unavailable; " + catalogEntryHint
	}
	counts := map[string]int{}
	for _, v := range items {
		counts[v.Kind]++
	}
	return fmt.Sprintf("catalog: builtin=%d mcp=%d skills=%d help=%d; %s", counts["builtin"], counts["mcp"], counts["skill"], counts["help"], catalogEntryHint)
}

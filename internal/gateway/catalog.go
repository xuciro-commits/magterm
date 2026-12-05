package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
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

	"magterm/internal/capability"
	"magterm/internal/engine"
	"magterm/internal/mcp"
)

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
	Kind     string          `json:"kind"`
	ID       string          `json:"id"`
	Title    string          `json:"title"`
	Summary  string          `json:"summary,omitempty"`
	Node     string          `json:"node,omitempty"`
	State    string          `json:"state,omitempty"`
	Call     string          `json:"call,omitempty"`
	Schema   json.RawMessage `json:"input_schema,omitempty"`
	terms    string
	revision int64
}

type catalogPage struct {
	Items      []catalogItem  `json:"items"`
	Counts     map[string]int `json:"counts"`
	Coverage   string         `json:"coverage"`
	Scope      string         `json:"scope,omitempty"`
	Unexpanded int            `json:"unexpanded_servers,omitempty"`
	NextCursor string         `json:"next_cursor,omitempty"`
	Unsearched []string       `json:"unsearched,omitempty"`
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

func catalogCallRequest(tool string, raw json.RawMessage) (r catalogRequest, handled, control bool, err error) {
	switch tool {
	case "nodes":
		var v NodesArgs
		if json.Unmarshal(raw, &v) != nil || (v.Action != "search" && v.Action != "inspect") {
			return r, false, false, nil
		}
		return catalogRequest{Action: v.Action, Query: v.Query, Kind: v.Kind, Node: v.Node, ID: v.ID, Operation: v.Operation, Limit: v.Limit, Cursor: v.Cursor}, true, len(v.AckIDs) != 0 || v.Handle != "", nil
	case "exec":
		var v ExecArgs
		if json.Unmarshal(raw, &v) != nil || v.Capability != "catalog" {
			return r, false, false, nil
		}
		if err = validateCatalogExec(v); err != nil {
			return r, true, false, err
		}
		args, err := json.Marshal(v.Arguments)
		if err != nil {
			return r, true, false, err
		}
		if err = json.Unmarshal(args, &r); err != nil {
			return r, true, false, err
		}
		r.Action = v.Operation
		if v.Node != "" {
			if r.Node != "" && r.Node != v.Node {
				return r, true, false, engine.ErrDenied
			}
			r.Node = v.Node
		}
		control = v.Handle != "" || len(v.AckIDs) != 0 || v.ReplyTo != "" || v.ReplyBody != "" || v.Friction != "" || v.Arguments["handle"] != nil || v.Arguments["task"] != nil
		return r, true, control, nil
	}
	return r, false, false, nil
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
		call := fmt.Sprintf("nodes(action=%q,id=%q)", "inspect", catalogID("builtin", v.Node, v.ID))
		switch v.ID {
		case "agent-browser":
			call = fmt.Sprintf("exec(node=%q,argv=[\"agent-browser\",\"--session\",\"NAME\",\"snapshot\",\"-i\"])", v.Node)
		case "glass":
			call = fmt.Sprintf("exec(node=%q,capability=\"glass\",operation=\"status\")", v.Node)
		case "human":
			call = fmt.Sprintf("exec(node=%q,capability=\"human\",operation=\"ask\",arguments={\"prompt\":\"...\"})", v.Node)
		case "collab":
			call = "exec(capability=\"collab\",operation=\"board\")"
		}
		out = append(out, catalogItem{Kind: "builtin", ID: catalogID("builtin", v.Node, v.ID), Title: catalogShort(v.Descriptor.Name, 80), Summary: catalogShort(v.Descriptor.Description, 120), Node: v.Node, State: v.State, Call: call, terms: v.ID + " " + terms})
	}
	all, e := s.MCPServerCatalog(fresh, node)
	if e != nil {
		return nil, e
	}
	for _, v := range all {
		if !allowed(v.Node) {
			continue
		}
		out = append(out, catalogItem{Kind: "mcp", ID: catalogID("mcp", v.ID), Title: catalogShort(v.Name, 80), Summary: "Inspect to discover tools / 展开工具", Node: v.Node, State: "unexpanded", Call: fmt.Sprintf("nodes(action=%q,id=%q)", "inspect", catalogID("mcp", v.ID)), terms: v.ID + " " + v.Name, revision: v.Revision})
	}
	if node == "" {
		skills, e := s.SkillCatalog(fresh, "")
		if e != nil {
			return nil, e
		}
		for _, v := range skills {
			out = append(out, catalogItem{Kind: "skill", ID: catalogID("skill", v.URI), Title: catalogShort(v.Name, 80), Summary: catalogShort(v.Description, 120), Call: fmt.Sprintf("nodes(action=%q,uri=%q)", "skills/read", v.URI), terms: v.Description})
		}
		human := helpVisible(s, p, fresh, "human.ask")
		for i, v := range catalogHelp {
			if strings.HasPrefix(v.key, "collab.") && !collab || strings.HasPrefix(v.key, "human.") && !human {
				continue
			}
			out = append(out, helpItem(i))
		}
	}
	return out, nil
}

type catalogQuery struct {
	text  string
	terms []string
}

func compileCatalogQuery(q string) catalogQuery {
	q = strings.ToLower(strings.TrimSpace(q))
	out := catalogQuery{text: q}
	seen := map[string]bool{}
	add := func(x string) {
		if !seen[x] {
			seen[x] = true
			out.terms = append(out.terms, x)
		}
	}
	for _, term := range strings.FieldsFunc(q, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) }) {
		add(term)
		rr := []rune(term)
		for i := 0; i+1 < len(rr); i++ {
			if unicode.Is(unicode.Han, rr[i]) && unicode.Is(unicode.Han, rr[i+1]) {
				add(string(rr[i : i+2]))
			}
		}
	}
	return out
}

func (q catalogQuery) score(v catalogItem) int {
	if q.text == "" {
		return 1
	}
	title, id := strings.ToLower(v.Title), strings.ToLower(v.ID)
	if q.text == title || q.text == id {
		return 1000
	}
	title += " " + id
	all := title + " " + strings.ToLower(v.Summary+" "+v.terms)
	score := 0
	if strings.Contains(title, q.text) {
		score += 100
	} else if strings.Contains(all, q.text) {
		score += 60
	}
	for _, x := range q.terms {
		if strings.Contains(title, x) {
			score += 12
		} else if strings.Contains(all, x) {
			score += 4
		}
	}
	return score
}

func catalogRank(items []catalogItem, q string) []catalogItem {
	query := compileCatalogQuery(q)
	type scored struct {
		item  catalogItem
		score int
	}
	ranked := make([]scored, 0, len(items))
	for _, v := range items {
		if n := query.score(v); n > 0 {
			ranked = append(ranked, scored{v, n})
		}
	}
	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		if a.score != b.score {
			return a.score > b.score
		}
		return a.item.ID < b.item.ID
	})
	out := make([]catalogItem, 0, len(ranked))
	for _, v := range ranked {
		out = append(out, v.item)
	}
	return out
}

func catalogCacheKey(p engine.Principal, server catalogItem) capability.Identity {
	parts, _ := catalogParts(server.ID, "mcp", 1)
	resource := ""
	if len(parts) > 0 {
		resource = parts[0]
	}
	return capability.Identity{Actor: p.Name, Resource: resource, Node: server.Node, Revision: strconv.FormatInt(server.revision, 10)}
}
func catalogCached(s *engine.Store, p engine.Principal, server catalogItem) ([]catalogItem, bool, bool) {
	tools, complete, ok := s.CapabilityRuntime.Catalog(catalogCacheKey(p, server))
	if !ok {
		return nil, false, false
	}
	parts, err := catalogParts(server.ID, "mcp", 1)
	if err != nil {
		return nil, false, false
	}
	out := make([]catalogItem, 0, len(tools))
	for _, t := range tools {
		out = append(out, catalogItem{Kind: "tool", ID: catalogID("tool", parts[0], t.Name), Title: catalogShort(t.Name, 80), Summary: catalogShort(t.Description, 120), Node: server.Node, Call: catalogToolCall(server.Node, parts[0], t.Name), Schema: t.Schema, terms: server.Title + " " + t.Description, revision: server.revision})
	}
	return out, complete, true
}
func catalogProbe(ctx context.Context, s *engine.Store, p engine.Principal, server catalogItem) ([]catalogItem, bool) {
	parts, e := catalogParts(server.ID, "mcp", 1)
	if e != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var tools []capability.ToolSummary
	complete := false
	truncated := false
	e = withMCPServer(ctx, s, p, parts[0], func(c context.Context, cs *mcp.ClientSession) error {
		cursor := ""
		seen := map[string]bool{}
		for page := 0; page < 32; page++ {
			r, e := cs.ListTools(c, &mcp.ListToolsParams{Cursor: cursor})
			if e != nil {
				return e
			}
			for _, t := range r.Tools {
				if len(tools) >= 2048 {
					return nil
				}
				if seen[t.Name] {
					continue
				}
				seen[t.Name] = true
				if len(t.Name) > 512 {
					truncated = true
					continue
				}
				raw, _ := json.Marshal(t.InputSchema)
				if len(raw) > 512 {
					raw = nil
				}
				tools = append(tools, capability.ToolSummary{Name: t.Name, Description: catalogShort(t.Description, 512), Schema: raw})
			}
			if r.NextCursor == "" {
				complete = !truncated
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
		complete = false
	}
	if live, e := mcpServerAccess(s, p, parts[0]); e != nil || live.Revision != server.revision || live.Node != server.Node {
		return nil, false
	}
	s.CapabilityRuntime.RememberCatalog(catalogCacheKey(p, server), tools, complete)
	out, _, _ := catalogCached(s, p, server)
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
	if rep, handled, err := staticHelp(s, p, r); handled {
		return rep, err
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
	probed := false
	query := compileCatalogQuery(r.Query)
	if strings.TrimSpace(r.Query) != "" && (r.Kind == "" || r.Kind == "tool") {
		var cold []catalogItem
		localMatch := false
		if r.Kind == "" {
			for _, v := range items {
				if v.Kind != "mcp" && query.score(v) >= 60 {
					localMatch = true
					break
				}
			}
		}
		for _, v := range servers {
			if tools, complete, ok := catalogCached(s, p, v); ok {
				items = append(items, tools...)
				if complete {
					expanded[v.ID] = v.revision
				}
			} else {
				cold = append(cold, v)
			}
		}
		sort.Slice(cold, func(i, j int) bool {
			a, b := query.score(cold[i]), query.score(cold[j])
			if a != b {
				return a > b
			}
			return cold[i].ID < cold[j].ID
		})
		probeCtx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
		defer cancel()
		for _, v := range cold {
			if localMatch || probeCtx.Err() != nil {
				break
			}
			probed = true
			tools, complete := catalogProbe(probeCtx, s, p, v)
			items = append(items, tools...)
			if complete {
				expanded[v.ID] = v.revision
			}
		}
	}

	current := items
	if probed {
		current, e = catalogLocal(s, p, r.Node)
		if e != nil {
			return ToolReply{}, e
		}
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
	if probed {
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
	}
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
	if coverage == "partial" {
		for _, v := range servers {
			if rev, ok := expanded[v.ID]; !ok || rev != v.revision {
				page.Unsearched = append(page.Unsearched, v.ID)
				if len(page.Unsearched) >= 3 {
					break
				}
			}
		}
	}
	b, _ := json.Marshal(page)
	for len(b) > catalogPageBudget-160 && len(page.Unsearched) > 0 {
		page.Unsearched = page.Unsearched[:len(page.Unsearched)-1]
		b, _ = json.Marshal(page)
	}
	return ToolReply{Text: string(b) + "\nCall directly using call; inspect for schema/details. Partial coverage: repeat search or inspect unsearched servers."}, nil
}

func catalogCursorDigest(r catalogRequest, ranked []catalogItem, counts map[string]int, coverage string, unexpanded int) string {
	h := sha256.New()
	var num [8]byte
	writeInt := func(n int64) { binary.LittleEndian.PutUint64(num[:], uint64(n)); h.Write(num[:]) }
	var scratch [4096]byte
	writeString := func(v string) {
		writeInt(int64(len(v)))
		for len(v) > 0 {
			n := copy(scratch[:], v)
			h.Write(scratch[:n])
			v = v[n:]
		}
	}
	writeString(r.Query)
	writeString(r.Kind)
	writeString(r.Node)
	writeString(coverage)
	writeInt(int64(unexpanded))
	// Fixed kind ordering. Unknown kinds are not emitted by the catalog.
	for _, k := range []string{"builtin", "mcp", "tool", "skill", "help"} {
		writeInt(int64(counts[k]))
	}
	writeInt(int64(len(ranked)))
	for _, v := range ranked {
		writeString(v.Kind)
		writeString(v.ID)
		writeString(v.Title)
		writeString(v.Summary)
		writeString(v.Node)
		writeString(v.State)
		writeString(v.Call)
		writeInt(v.revision)
		writeInt(int64(len(v.Schema)))
		h.Write(v.Schema)
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

func catalogPaginate(r catalogRequest, ranked []catalogItem, counts map[string]int, coverage string, unexpanded int) (catalogPage, error) {
	p := catalogPage{Items: []catalogItem{}, Counts: counts, Coverage: coverage, Unexpanded: unexpanded}
	prefix := catalogCursorDigest(r, ranked, counts, coverage, unexpanded)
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
	base, e := json.Marshal(p)
	if e != nil {
		return p, e
	}
	used := len(base)
	p.Items = make([]catalogItem, 0, min(limit, len(ranked)-offset))
	for i := offset; i < len(ranked) && len(p.Items) < limit; i++ {
		v := ranked[i]
		b, e := json.Marshal(v)
		if e != nil {
			return p, e
		}
		next := ""
		cursorBytes := 0
		if i+1 < len(ranked) {
			next = prefix + "." + strconv.Itoa(i+1)
			cursorBytes = len(`,"next_cursor":""`) + len(next)
		}
		add := len(b)
		if len(p.Items) > 0 {
			add++
		}
		if used+add+cursorBytes > catalogPageBudget-220 {
			if len(p.Items) == 0 {
				return p, errors.New("catalog item exceeds page budget; inspect exact capability")
			}
			break
		}
		p.Items = append(p.Items, v)
		p.NextCursor = next
		used += add
	}

	return p, nil
}

func catalogInspect(ctx context.Context, s *engine.Store, p engine.Principal, r catalogRequest) (ToolReply, error) {
	if len(r.ID) == 0 || len(r.ID) > 2048 || !utf8.ValidString(r.ID) {
		return ToolReply{}, errors.New("invalid catalog id")
	}
	if rep, handled, err := staticHelp(s, p, r); handled {
		return rep, err
	}
	if p.Delegated {
		return ToolReply{}, engine.ErrDenied
	}
	fresh, err := s.CurrentPrincipal(p)
	if err != nil {
		return ToolReply{}, err
	}
	allowed := func(node string) bool {
		return (r.Node == "" || r.Node == node) && p.AllowsNode(node) && fresh.AllowsNode(node)
	}
	kind, _, _ := strings.Cut(r.ID, ":")
	switch kind {
	case "tool", "mcp":
		n := 1
		if kind == "tool" {
			n = 2
		}
		parts, err := catalogParts(r.ID, kind, n)
		if err != nil {
			return ToolReply{}, err
		}
		v, err := mcpServerAccess(s, fresh, parts[0])
		if err != nil || !allowed(v.Node) {
			return ToolReply{}, engine.ErrNotFound
		}
		if kind == "mcp" {
			return catalogInspectServer(ctx, s, p, catalogItem{ID: r.ID, Node: v.Node, revision: v.Revision}, parts[0], r)
		}
		rep, err := mcpLibraryDispatch(ctx, s, p, NodesArgs{Action: "mcp/describe", Capability: parts[0], Node: v.Node, Operation: parts[1]})
		if err != nil {
			return ToolReply{}, err
		}
		if live, err := mcpServerAccess(s, p, parts[0]); err != nil || live.Revision != v.Revision || live.Node != v.Node {
			return ToolReply{}, engine.ErrDenied
		}
		rep.Text += "\nInvoke: " + catalogToolCall(v.Node, parts[0], parts[1])
		rep.Structured = nil
		return rep, nil
	case "builtin":
		parts, err := catalogParts(r.ID, kind, 2)
		if err != nil || !allowed(parts[0]) {
			return ToolReply{}, engine.ErrNotFound
		}
		return discoverCapabilities(ctx, s, fresh, NodesArgs{Action: "describe", Node: parts[0], Capability: parts[1], Operation: r.Operation})
	case "skill":
		parts, err := catalogParts(r.ID, kind, 1)
		if err != nil || r.Node != "" {
			return ToolReply{}, engine.ErrNotFound
		}
		rows, err := s.SkillCatalog(fresh, parts[0])
		if err != nil {
			return ToolReply{}, err
		}
		if len(rows) != 1 {
			return ToolReply{}, engine.ErrNotFound
		}
		return ToolReply{Text: fmt.Sprintf("%s\nRead: nodes(action=\"skills/read\",uri=%q)", catalogShort(rows[0].Description, 120), parts[0])}, nil
	}
	return ToolReply{}, engine.ErrNotFound
}

func catalogToolCall(node, capability, operation string) string {
	return fmt.Sprintf("exec(node=%q,capability=%q,operation=%q,arguments={...})", node, capability, operation)
}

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
			items = append(items, catalogItem{Kind: "tool", ID: catalogID("tool", id, t.Name), Title: catalogShort(t.Name, 80), Summary: catalogShort(t.Description, 120), Node: v.Node, Call: catalogToolCall(v.Node, id, t.Name)})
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

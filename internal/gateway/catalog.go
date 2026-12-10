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
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"magterm/internal/capability"
	"magterm/internal/engine"
	"magterm/internal/mcp"
)

const catalogEntryHint = `nodes(action="search",query="...") or exec(capability="catalog",operation="search",arguments={"query":"..."})`
const catalogInstructions = "exec executes commands; session manages PTY; io resumes jobs; jobs lists tasks; nodes lists nodes. Discover tools, skills and help with " + catalogEntryHint + ". Before work, if identity is unbound, exec(capability=\"collab\",operation=\"checkin\",arguments={\"role\":\"current task\",\"name\":\"optional dev name\",\"gender\":\"female|male\"}); reuse the returned handle on every call in this chat (never another chat's handle). Pass Chinese task=\"中文意图\" on exec/session commands. Known operations can be called directly."
const catalogPageBudget = 4096

type catalogRequest struct {
	Action    string `json:"action,omitempty"`
	Handle    string `json:"handle,omitempty"`
	Task      string `json:"task,omitempty"`
	Query     string `json:"query,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Node      string `json:"node,omitempty"`
	ID        string `json:"id,omitempty"`
	Operation string `json:"operation,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
}

type catalogItem = capability.CatalogItem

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
		return engine.WithEffect(errors.New(`catalog is a read-only query; use operation and arguments. Register work separately: exec(capability="collab",operation="checkin",arguments={"role":"...","name":"可选工程师姓名","gender":"female|male"})`), engine.EffectNone)
	}
	return nil
}

func catalogCallRequest(a parsedPrimitiveArgs) (r catalogRequest, handled, control bool, err error) {
	if a.Err != nil {
		return r, false, false, nil
	}
	switch a.Tool {
	case "nodes":
		v := a.Nodes
		if _, ok := catalogOperationByName(v.Action); !ok {
			return r, false, false, nil
		}
		if v.Action == "inspect" && v.Node != "" && v.ID == "" && v.Capability != "" {
			if _, ok := descriptor(v.Capability); ok {
				v.ID = catalogID("builtin", v.Node, v.Capability)
			} else if _, ok := nativeGuideByID(v.Capability); ok {
				v.ID = catalogID("builtin", v.Node, v.Capability)
			}
		}
		return catalogRequest{Action: v.Action, Query: v.Query, Kind: v.Kind, Node: v.Node, ID: v.ID, Operation: v.Operation, Limit: v.Limit, Cursor: v.Cursor}, true, len(v.AckIDs) != 0 || v.Handle != "", nil
	case "exec":
		v := a.Exec
		if v.Capability != "catalog" {
			return r, false, false, nil
		}
		if err = validateCatalogExec(v); err != nil {
			return r, true, false, err
		}
		args, err := json.Marshal(v.Arguments)
		if err != nil {
			return r, true, false, err
		}
		if err = decodeBytes(args, &r); err != nil {
			return r, true, false, err
		}
		if _, ok := catalogOperationByName(v.Operation); !ok {
			return r, true, false, errors.New("catalog supports search and inspect")
		}
		if r.Action != "" && r.Action != v.Operation {
			return r, true, false, errors.New("conflicting catalog operation and arguments.action")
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

func catalogLocal(s *engine.Store, p engine.Principal, node string) ([]*catalogItem, error) {
	return catalogLocalBase(s, p, node, true)
}
func catalogLocalBase(s *engine.Store, p engine.Principal, node string, includeSkills bool) ([]*catalogItem, error) {
	if p.Delegated {
		return nil, engine.ErrDenied
	}
	fresh, e := s.CurrentPrincipal(p)
	if e != nil {
		return nil, e
	}
	allowed := func(n string) bool { return (node == "" || node == n) && p.AllowsNode(n) && fresh.AllowsNode(n) }
	// Help projections are process-wide immutable values. Reference them
	// rather than copying large prepared documents on every request. Dynamic
	// sources are still authorized and projected from the live store.
	out := make([]*catalogItem, 0, len(catalogHelp)+12)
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
		f := projectCapabilityState(v, nil)
		call := builtinReadyCall(v)
		if f.state != discoveryReady {
			call = fmt.Sprintf("nodes(action=%q,id=%q)", "inspect", catalogID("builtin", v.Node, v.ID))
		}
		out = append(out, &catalogItem{Kind: "builtin", ID: catalogID("builtin", v.Node, v.ID), Title: catalogShort(v.Descriptor.Name, 80), Summary: catalogShort(v.Descriptor.Description, 120), Node: v.Node, State: f.state, Call: call, Terms: v.ID + " " + terms, Layer: discoveryLayer("builtin", v.ID)})
	}
	all, e := s.MCPServerCatalog(fresh, node)
	if e != nil {
		return nil, e
	}
	for _, v := range all {
		if !allowed(v.Node) {
			continue
		}
		out = append(out, &catalogItem{Kind: "mcp", Layer: discoveryLayer("mcp", v.ID), ID: catalogID("mcp", v.ID), Title: catalogShort(v.Name, 80), Summary: "Inspect to discover tools / 展开工具", Node: v.Node, State: "unexpanded", Call: fmt.Sprintf("nodes(action=%q,id=%q)", "inspect", catalogID("mcp", v.ID)), Terms: v.ID + " " + v.Name, Revision: v.Revision})
	}
	if allowed("local") {
		assets, e := s.ListPrecipitatedAssets(context.Background(), fresh, fresh.Workspace, true)
		if e != nil {
			return nil, e
		}
		for _, a := range assets {
			item := assetCatalogItem(a)
			out = append(out, &item)
		}
	}
	if node == "" {
		if includeSkills {
			skills, e := s.SkillCatalog(fresh, "")
			if e != nil {
				return nil, e
			}
			for _, v := range skills {
				item := skillCatalogItem(v)
				out = append(out, &item)
			}
		}
		human := helpVisible(s, p, fresh, "human.ask")
		for i, v := range catalogHelp {
			if strings.HasPrefix(v.key, "collab.") && !collab || (strings.HasPrefix(v.key, "human.") || strings.HasPrefix(v.key, "glass.")) && !human {
				continue
			}
			out = append(out, &helpProjection()[i])
		}
	} else if allowed(node) && capabilityShell(s, fresh) {
		help := helpProjection()
		for i := range help {
			if help[i].Layer == "foundation" {
				out = append(out, &help[i])
			}
		}
	}
	return out, nil
}

func assetCatalogItem(a engine.PrecipitatedAsset) catalogItem {
	allTerms := append([]string{a.ID, a.Tier, a.Title, a.Terms}, a.MatchSubstrings...)
	allTerms = append(allTerms, a.ReplacesFamilies...)
	verState := a.VerificationState
	if verState == "" {
		verState = "registered_unverified"
	}
	verPrefix := "[试用资产·未独立验收] "
	if verState == "owner_verified" {
		verPrefix = "[主人已核验] "
	}
	return catalogItem{
		Kind:     "asset",
		Layer:    discoveryLayer("asset", a.ID),
		ID:       catalogID("asset", a.ID),
		Title:    catalogShort(a.Title, 80),
		Summary:  catalogShort(verPrefix+a.Summary, 120),
		Node:     "local",
		State:    a.Tier + ":" + verState,
		Call:     a.CallTemplate,
		Terms:    strings.Join(allTerms, " "),
		Revision: a.UpdatedAt,
	}
}

func skillCatalogItem(v engine.SkillCatalogEntry) catalogItem {
	return catalogItem{Kind: "skill", Layer: discoveryLayer("skill", v.Name), ID: catalogID("skill", v.URI), Title: catalogShort(v.Name, 80), Summary: catalogShort(v.Description, 120), Call: fmt.Sprintf("nodes(action=%q,uri=%q)", "skills/read", v.URI), Terms: v.Description}
}
func catalogSkillIndex(s *engine.Store, p engine.Principal) (*capability.CatalogIndex, []catalogItem, error) {
	for i := 0; i < 2; i++ {
		stamp, n, e := s.SkillCatalogStamp(p)
		if e != nil {
			return nil, nil, e
		}
		key := capability.Identity{Actor: p.Name, Resource: "@skills", Node: "local", Revision: stamp}
		if stamp != "" {
			if index, _, ok := s.CapabilityRuntime.Catalog(key); ok && index.Len() == n {
				return index, nil, nil
			}
		}
		skills, e := s.SkillCatalog(p, "")
		if e != nil {
			return nil, nil, e
		}
		items := make([]catalogItem, 0, len(skills))
		for _, v := range skills {
			items = append(items, skillCatalogItem(v))
		}
		if stamp == "" {
			return nil, items, nil
		}
		next, count, e := s.SkillCatalogStamp(p)
		if e != nil {
			return nil, nil, e
		}
		if next != stamp || count != len(items) {
			continue
		}
		s.CapabilityRuntime.RememberCatalog(key, items, true)
		if index, _, ok := s.CapabilityRuntime.Catalog(key); ok {
			return index, nil, nil
		}
		return nil, items, nil
	}
	return nil, nil, errors.New("skill catalog changed during discovery; repeat search")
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

func (q catalogQuery) score(v catalogItem) int { return v.Score(q.text, q.terms) }

func compareCatalogMatches(a, b capability.CatalogMatch) int {
	if a.Score != b.Score {
		return b.Score - a.Score
	}
	return strings.Compare(a.Item.ID, b.Item.ID)
}
func rankCatalogMatches(ranked []capability.CatalogMatch) {
	slices.SortFunc(ranked, compareCatalogMatches)
}

// Select the first page without materializing/sorting every broad match.
func addCatalogTop(top []capability.CatalogMatch, m capability.CatalogMatch, limit int) []capability.CatalogMatch {
	if len(top) == limit && compareCatalogMatches(m, top[len(top)-1]) >= 0 {
		return top
	}
	i, _ := slices.BinarySearchFunc(top, m, compareCatalogMatches)
	if len(top) < limit {
		top = append(top, capability.CatalogMatch{})
	}
	copy(top[i+1:], top[i:])
	top[i] = m
	return top
}

func catalogRank(items []catalogItem, q string) []catalogItem {
	query := compileCatalogQuery(q)
	ranked := make([]capability.CatalogMatch, 0, len(items))
	for i := range items {
		if n := items[i].Score(query.text, query.terms); n > 0 {
			ranked = append(ranked, capability.CatalogMatch{Item: &items[i], Score: n})
		}
	}
	rankCatalogMatches(ranked)
	out := make([]catalogItem, 0, len(ranked))
	for _, v := range ranked {
		out = append(out, *v.Item)
	}
	return out
}

func catalogCacheKey(p engine.Principal, server catalogItem) capability.Identity {
	parts, _ := catalogParts(server.ID, "mcp", 1)
	resource := ""
	if len(parts) > 0 {
		resource = parts[0]
	}
	return capability.Identity{Actor: p.Name, Resource: resource, Node: server.Node, Revision: strconv.FormatInt(server.Revision, 10)}
}
func catalogCached(s *engine.Store, p engine.Principal, server catalogItem) (*capability.CatalogIndex, bool, bool) {
	return s.CapabilityRuntime.Catalog(catalogCacheKey(p, server))
}

func catalogToolItem(server catalogItem, resource, name, description string, schema json.RawMessage) catalogItem {
	return catalogItem{Kind: "tool", Layer: discoveryLayer("tool", name), ID: catalogID("tool", resource, name), Title: catalogShort(name, 80), Summary: catalogShort(description, 120), Node: server.Node, Call: catalogToolCall(server.Node, resource, name), Schema: schema, Terms: server.Title + " " + description, Revision: server.Revision}
}

func catalogProbe(ctx context.Context, s *engine.Store, p engine.Principal, server catalogItem) (*capability.CatalogIndex, bool) {
	parts, e := catalogParts(server.ID, "mcp", 1)
	if e != nil {
		return nil, false
	}
	finish, ok := s.CapabilityRuntime.ReserveCatalogProbe(catalogCacheKey(p, server))
	if !ok {
		return nil, false
	}
	defer finish(nil, false)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tools := make([]catalogItem, 0)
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
				tools = append(tools, catalogToolItem(server, parts[0], t.Name, catalogShort(t.Description, 512), raw))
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
	if live, e := mcpServerAccess(s, p, parts[0]); e != nil || live.Revision != server.Revision || live.Node != server.Node {
		return nil, false
	}
	finish(tools, complete)
	out, _, _ := catalogCached(s, p, server)
	return out, complete
}

func catalogSearch(ctx context.Context, s *engine.Store, p engine.Principal, r catalogRequest) (ToolReply, error) {
	if len(r.Query) > 512 || len(r.Cursor) > 128 || r.Limit < 0 || r.Limit > 20 {
		return ToolReply{}, errors.New("invalid catalog query, limit or cursor")
	}
	switch r.Kind {
	case "", "builtin", "mcp", "tool", "skill", "help", "asset":
	default:
		return ToolReply{}, errors.New("unknown catalog kind")
	}
	if rep, handled, err := staticHelp(s, p, r); handled {
		return rep, err
	}

	items, e := catalogItemsForQuery(ctx, s, p, r)
	if e != nil {
		return ToolReply{}, e
	}
	query := compileCatalogQuery(r.Query)
	var skillIndex *capability.CatalogIndex
	var skillRaw []catalogItem
	if r.Node == "" {
		skillIndex, skillRaw, e = catalogSkillIndex(s, p)
		if e != nil {
			return ToolReply{}, e
		}
	}
	expand := query.text != "" && (r.Kind == "" || r.Kind == "tool")
	var cold []catalogItem
	localMatch := false
	if expand && r.Kind == "" {
		if skillIndex != nil {
			skillIndex.VisitMatches(query.text, query.terms, func(m capability.CatalogMatch) {
				if m.Score >= 60 {
					localMatch = true
				}
			})
		}
		for i := range skillRaw {
			if skillRaw[i].Score(query.text, query.terms) >= 60 {
				localMatch = true
				break
			}
		}
	}
	if expand {
		for _, v := range items {
			if v.Kind == "mcp" {
				if _, _, ok := catalogCached(s, p, *v); !ok {
					cold = append(cold, *v)
				}
			} else if r.Kind == "" && v.Score(query.text, query.terms) >= 60 {
				localMatch = true
			}
		}
	}
	if !localMatch && len(cold) > 0 {
		// Least-recently-attempted sources first. Query score only breaks
		// ties, so slow early servers cannot starve never-attempted ones.
		attempts := make(map[string]time.Time, len(cold))
		for _, v := range cold {
			attempts[v.ID] = s.CapabilityRuntime.CatalogLastAttempt(catalogCacheKey(p, v))
		}
		sort.Slice(cold, func(i, j int) bool {
			a, b := attempts[cold[i].ID], attempts[cold[j].ID]
			if !a.Equal(b) {
				return a.Before(b)
			}
			sa, sb := query.score(cold[i]), query.score(cold[j])
			if sa != sb {
				return sa > sb
			}
			return cold[i].ID < cold[j].ID
		})
		probeCtx, cancel := context.WithTimeout(ctx, 3500*time.Millisecond)
		pending := make(chan catalogItem, len(cold))
		for _, v := range cold {
			pending <- v
		}
		close(pending)
		var wg sync.WaitGroup
		for i := 0; i < min(3, len(cold)); i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for v := range pending {
					if probeCtx.Err() != nil {
						return
					}
					_, _ = catalogProbe(probeCtx, s, p, v)
				}
			}()
		}
		wg.Wait()
		cancel()
		// Never retain an earlier authorized server set after downstream I/O.
		items, e = catalogItemsForQuery(ctx, s, p, r)
		if e != nil {
			return ToolReply{}, e
		}
		if r.Node == "" {
			skillIndex, skillRaw, e = catalogSkillIndex(s, p)
			if e != nil {
				return ToolReply{}, e
			}
		}
	}
	var indexes []*capability.CatalogIndex
	var unsearched []string
	counts := map[string]int{}
	if skillIndex != nil {
		counts["skill"] = skillIndex.Len()
		if r.Kind == "" || r.Kind == "skill" {
			indexes = append(indexes, skillIndex)
		}
	} else {
		for i := range skillRaw {
			items = append(items, &skillRaw[i])
		}
	}

	seen := make(map[string]bool, len(items))
	var matches, exact []capability.CatalogMatch
	for i := range items {
		v := items[i]
		if seen[v.ID] {
			continue
		}
		seen[v.ID] = true
		counts[v.Kind]++
		if v.Kind == "mcp" {
			index, complete, ok := catalogCached(s, p, *v)
			if !expand || !ok || !complete {
				unsearched = append(unsearched, v.ID)
			}
			if expand && ok {
				counts["tool"] += index.Len()
				indexes = append(indexes, index)
			}
		}
		if r.Kind == "" || v.Kind == r.Kind {
			if n := v.Score(query.text, query.terms); n > 0 {
				matches = append(matches, capability.CatalogMatch{Item: v, Score: n})
				if v.Exact(query.text) {
					exact = append(exact, capability.CatalogMatch{Item: v, Score: n})
				}
			}
		}
	}
	for _, v := range indexes {
		exact = v.Exact(query.text, exact)
	}
	scope := ""
	// Exact lookup is a narrow projection, like exact static help.
	// All exact matches across authorized sources are retained.
	size := 0
	if query.text != "" && len(exact) > 0 {
		matches = exact
		scope = "exact"
		size = len(matches)
		rankCatalogMatches(matches)
	} else if r.Cursor == "" {
		limit := r.Limit
		if limit == 0 {
			limit = 5
			if r.Query == "" {
				limit = 15
			}
		}
		top := make([]capability.CatalogMatch, 0, limit)
		visit := func(m capability.CatalogMatch) { size++; top = addCatalogTop(top, m, limit) }
		for _, m := range matches {
			visit(m)
		}
		for _, v := range indexes {
			v.VisitMatches(query.text, query.terms, visit)
		}
		matches = top
	} else {
		for _, v := range indexes {
			matches = v.Match(query.text, query.terms, matches)
		}
		size = len(matches)
		rankCatalogMatches(matches)
	}
	coverage := "complete"
	if len(unsearched) > 0 && (r.Kind == "" || r.Kind == "tool") {
		coverage = "partial"
	}
	// Invalidate pages whenever their authorized source set or content
	// changes. The cached per-source fingerprints avoid re-hashing 10k
	// documents every time; all sources and ordering are deterministic.
	w := catalogCursorWriter(r, counts, coverage, len(unsearched))
	w.String(scope)
	w.Int(int64(size))
	w.Int(int64(len(items)))
	for i := range items {
		w.Item(items[i])
	}
	w.Int(int64(len(indexes)))
	for _, index := range indexes {
		w.Index(index)
	}
	sum := w.Sum()
	prefix := hex.EncodeToString(sum[:12])
	page, e := catalogPaginateWithPrefix(r, size, func(i int) *catalogItem { return matches[i].Item }, counts, coverage, len(unsearched), prefix)
	if e != nil {
		return ToolReply{}, e
	}
	page.Scope = scope
	if coverage == "partial" {
		page.Unsearched = unsearched[:min(3, len(unsearched))]
	}
	b, _ := json.Marshal(page)
	for len(b) > catalogPageBudget-160 && len(page.Unsearched) > 0 {
		page.Unsearched = page.Unsearched[:len(page.Unsearched)-1]
		b, _ = json.Marshal(page)
	}
	return ToolReply{Text: string(b) + "\nCall directly using call; inspect for schema/details. Partial coverage: repeat search or inspect unsearched servers."}, nil
}

func catalogCursorWriter(r catalogRequest, counts map[string]int, coverage string, unexpanded int) *capability.CatalogHashWriter {
	w := capability.NewCatalogHashWriter()
	w.String(r.Query)
	w.String(r.Kind)
	w.String(r.Node)
	w.String(coverage)
	w.Int(int64(unexpanded))
	for _, k := range []string{"builtin", "mcp", "tool", "skill", "help", "asset"} {
		w.Int(int64(counts[k]))
	}
	return w
}
func catalogCursorDigest(r catalogRequest, n int, at func(int) *catalogItem, counts map[string]int, coverage string, unexpanded int) string {
	w := catalogCursorWriter(r, counts, coverage, unexpanded)
	w.Int(int64(n))
	for i := 0; i < n; i++ {
		w.Item(at(i))
	}
	sum := w.Sum()
	return hex.EncodeToString(sum[:12])
}
func catalogPaginate(r catalogRequest, ranked []catalogItem, counts map[string]int, coverage string, unexpanded int) (catalogPage, error) {
	return catalogPaginateRows(r, len(ranked), func(i int) *catalogItem { return &ranked[i] }, counts, coverage, unexpanded)
}
func catalogPaginateRows(r catalogRequest, size int, at func(int) *catalogItem, counts map[string]int, coverage string, unexpanded int) (catalogPage, error) {
	return catalogPaginateWithPrefix(r, size, at, counts, coverage, unexpanded, catalogCursorDigest(r, size, at, counts, coverage, unexpanded))
}
func catalogPaginateWithPrefix(r catalogRequest, size int, at func(int) *catalogItem, counts map[string]int, coverage string, unexpanded int, prefix string) (catalogPage, error) {
	p := catalogPage{Items: []catalogItem{}, Counts: counts, Coverage: coverage, Unexpanded: unexpanded}
	offset := 0
	if r.Cursor != "" {
		a, b, ok := strings.Cut(r.Cursor, ".")
		n, e := strconv.Atoi(b)
		if !ok || a != prefix || e != nil || n < 0 || n >= size {
			return p, errors.New("catalog changed or invalid cursor; repeat search")
		}
		offset = n
	}
	limit := r.Limit
	if limit == 0 {
		limit = 5
		if r.Query == "" && size <= 15 {
			limit = 15
		}
	}
	base, e := json.Marshal(p)
	if e != nil {
		return p, e
	}
	used := len(base)
	p.Items = make([]catalogItem, 0, min(limit, size-offset))
	for i := offset; i < size && len(p.Items) < limit; i++ {
		v := *at(i)
		b, e := json.Marshal(v)
		if e != nil {
			return p, e
		}
		next := ""
		cursorBytes := 0
		if i+1 < size {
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
			return catalogInspectServer(ctx, s, p, catalogItem{ID: r.ID, Node: v.Node, Revision: v.Revision}, parts[0], r)
		}
		rep, err := dispatchNodeOperation(ctx, s, p, NodesArgs{Action: "mcp/describe", Capability: parts[0], Node: v.Node, Operation: parts[1]})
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
		if rep, handled, e := inspectNative(ctx, s, fresh, parts[0], parts[1]); handled {
			return rep, e
		}
		return discoverCapabilities(ctx, s, fresh, NodesArgs{Action: "describe", Node: parts[0], Capability: parts[1], Operation: r.Operation})
	case "asset":
		parts, err := catalogParts(r.ID, kind, 1)
		if err != nil || !allowed("local") {
			return ToolReply{}, engine.ErrNotFound
		}
		a, err := s.GetPrecipitatedAsset(ctx, fresh, parts[0])
		if err != nil || !a.ActiveForCatalog() {
			return ToolReply{}, engine.ErrNotFound
		}
		verLabel := "试用登记·未独立验收（调用前请核验命令模板与路径副作用边界）"
		if a.VerificationState == "owner_verified" {
			verLabel = "主人已独立核验（" + catalogShort(a.VerificationNote, 80) + "）"
		}
		return ToolReply{Text: fmt.Sprintf("[%s] %s [verification=%s · %s]\n%s\nInvoke: %s", a.Tier, a.Title, a.VerificationState, verLabel, a.Summary, a.CallTemplate)}, nil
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
	if live, e := mcpServerAccess(s, p, id); e != nil || live.Revision != v.Revision || live.Node != v.Node {
		return ToolReply{}, engine.ErrDenied
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	raw, _ := json.Marshal([]any{id, v.Revision, c.Upstream, items, next})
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
	op, ok := catalogOperationByName(r.Action)
	if !ok {
		return ToolReply{}, engine.WithEffect(errors.New("catalog supports search and inspect"), engine.EffectNone)
	}
	rep, err := op.run(ctx, s, p, r)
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

func builtinReadyCall(v capabilityView) string {
	switch v.ID {
	case "agent-browser":
		return fmt.Sprintf("exec(node=%q,argv=[\"agent-browser\",\"--session\",\"NAME\",\"snapshot\",\"-i\"])", v.Node)
	case "glass":
		return fmt.Sprintf("exec(node=%q,capability=\"glass\",operation=\"status\")", v.Node)
	case "human":
		return fmt.Sprintf("exec(node=%q,capability=\"human\",operation=\"ask\",arguments={\"prompt\":\"...\"})", v.Node)
	case "collab":
		return "exec(capability=\"collab\",operation=\"board\") — if already registered, add the handle returned by checkin as a top-level exec field (not inside arguments); omit it on the first call"
	default:
		return fmt.Sprintf("nodes(action=%q,id=%q)", "inspect", catalogID("builtin", v.Node, v.ID))
	}
}

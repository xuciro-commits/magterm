package capmine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// RouteMetricsSummary aggregates gateway-observed route_task_metrics rows while
// keeping unobserved host model token consumption explicitly marked "unknown".
type RouteMetricsSummary struct {
	TaskHandles     int    `json:"task_handles"`
	BoundHandles    int    `json:"bound_handles"`
	TotalCalls      uint64 `json:"total_calls"`
	FailedCalls     uint64 `json:"failed_calls"`
	DiscoverCalls   uint64 `json:"discover_calls"`
	InspectCalls    uint64 `json:"inspect_calls"`
	ExecuteCalls    uint64 `json:"execute_calls"`
	ResumeCalls     uint64 `json:"resume_calls"`
	QueryCalls      uint64 `json:"query_calls"`
	ControlCalls    uint64 `json:"control_calls"`
	DurationUs      uint64 `json:"duration_us"`
	WaitedMs        uint64 `json:"waited_ms"`
	RPCErrorBytes   uint64 `json:"rpc_error_bytes"`
	IncompleteCalls uint64 `json:"incomplete_calls"`
	HighRetryTasks  int    `json:"high_retry_tasks"`
	ModelTokens     string `json:"model_tokens"`
}

// CandidateRouteMetrics attaches observed gateway call/retry accounting to a
// candidate without conflating gateway frames with unobserved host LLM tokens.
type CandidateRouteMetrics struct {
	MatchedHandles int    `json:"matched_handles"`
	Calls          uint64 `json:"calls"`
	FailedCalls    uint64 `json:"failed_calls"`
	ResumeCalls    uint64 `json:"resume_calls"`
	DurationUs     uint64 `json:"duration_us"`
	WaitedMs       uint64 `json:"waited_ms"`
	ModelTokens    string `json:"model_tokens"`
}

type rawMCPJobRow struct {
	id         string
	actor      string
	node       string
	capability string
	operation  string
	state      string
	createdMs  int64
	updatedMs  int64
	errText    string
}

type rawRouteTaskMetric struct {
	actor       string
	node        string
	handle      string
	updatedAtMs int64
	calls       uint64
	failed      uint64
	discover    uint64
	inspect     uint64
	execute     uint64
	resume      uint64
	query       uint64
	control     uint64
	durationUs  uint64
	waitedMs    uint64
	rpcErrBytes uint64
	incomplete  uint64
}

func loadMCPJobsSource(ctx context.Context, tx *sql.Tx, opts ScanOptions) (*int, []rawMCPJobRow, error) {
	q := "SELECT count(*) FROM mcp_jobs WHERE 1=1"
	var args []any
	if opts.SinceMs > 0 {
		q += " AND created >= ?"
		args = append(args, opts.SinceMs)
	}
	if opts.UntilMs > 0 {
		q += " AND created < ?"
		args = append(args, opts.UntilMs)
	}
	var count int
	if err := tx.QueryRowContext(ctx, q, args...).Scan(&count); err != nil {
		return nil, nil, err
	}
	hasCols, err := tableHasColumns(ctx, tx, "mcp_jobs", "capability", "operation", "state", "updated")
	if err != nil {
		return nil, nil, err
	}
	if !hasCols || count == 0 {
		return &count, nil, nil
	}
	rowQ := `SELECT id, COALESCE(actor,''), COALESCE(node,'local'), COALESCE(capability,''), COALESCE(operation,''), COALESCE(state,'unknown'), created, updated, COALESCE(error,'') FROM mcp_jobs WHERE 1=1`
	if opts.SinceMs > 0 {
		rowQ += " AND created >= ?"
	}
	if opts.UntilMs > 0 {
		rowQ += " AND created < ?"
	}
	rowQ += " ORDER BY created ASC, id ASC"
	rows, err := tx.QueryContext(ctx, rowQ, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	items := make([]rawMCPJobRow, 0, min(count, 1024))
	for rows.Next() {
		var r rawMCPJobRow
		if err := rows.Scan(&r.id, &r.actor, &r.node, &r.capability, &r.operation, &r.state, &r.createdMs, &r.updatedMs, &r.errText); err != nil {
			return nil, nil, err
		}
		items = append(items, r)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return &count, items, nil
}

func loadRouteTaskMetricsSource(ctx context.Context, tx *sql.Tx, opts ScanOptions, bindings map[string]string) (*RouteMetricsSummary, []rawRouteTaskMetric, error) {
	q := `SELECT COALESCE(actor,''), COALESCE(node,'local'), COALESCE(handle,''), metrics, updated_at FROM route_task_metrics WHERE 1=1`
	var args []any
	if opts.SinceMs > 0 {
		q += " AND updated_at >= ?"
		args = append(args, opts.SinceMs)
	}
	if opts.UntilMs > 0 {
		q += " AND updated_at < ?"
		args = append(args, opts.UntilMs)
	}
	q += " ORDER BY updated_at ASC, handle ASC"
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	sum := &RouteMetricsSummary{ModelTokens: "unknown"}
	var items []rawRouteTaskMetric
	for rows.Next() {
		var actor, node, handle, rawJSON string
		var updatedAt int64
		if err := rows.Scan(&actor, &node, &handle, &rawJSON, &updatedAt); err != nil {
			return nil, nil, err
		}
		var payload struct {
			Calls         uint64 `json:"calls"`
			Failed        uint64 `json:"failed"`
			Discover      uint64 `json:"discover"`
			Inspect       uint64 `json:"inspect"`
			Execute       uint64 `json:"execute"`
			Resume        uint64 `json:"resume"`
			Query         uint64 `json:"query"`
			Control       uint64 `json:"control"`
			DurationUs    uint64 `json:"duration_us"`
			WaitedMs      uint64 `json:"waited_ms"`
			RPCErrorBytes uint64 `json:"rpc_error_bytes"`
			Incomplete    uint64 `json:"incomplete"`
		}
		if err := json.Unmarshal([]byte(rawJSON), &payload); err != nil {
			return nil, nil, fmt.Errorf("decode route_task_metrics (%s/%s/%s): %w", actor, node, handle, err)
		}
		sum.TaskHandles++
		if bindings[handle] != "" || strings.HasPrefix(handle, "ch_") {
			sum.BoundHandles++
		}
		sum.TotalCalls += payload.Calls
		sum.FailedCalls += payload.Failed
		sum.DiscoverCalls += payload.Discover
		sum.InspectCalls += payload.Inspect
		sum.ExecuteCalls += payload.Execute
		sum.ResumeCalls += payload.Resume
		sum.QueryCalls += payload.Query
		sum.ControlCalls += payload.Control
		sum.DurationUs += payload.DurationUs
		sum.WaitedMs += payload.WaitedMs
		sum.RPCErrorBytes += payload.RPCErrorBytes
		sum.IncompleteCalls += payload.Incomplete
		if isHighRetryMetric(payload.Execute, payload.Resume, payload.Failed) {
			sum.HighRetryTasks++
		}
		items = append(items, rawRouteTaskMetric{
			actor:       actor,
			node:        node,
			handle:      handle,
			updatedAtMs: updatedAt,
			calls:       payload.Calls,
			failed:      payload.Failed,
			discover:    payload.Discover,
			inspect:     payload.Inspect,
			execute:     payload.Execute,
			resume:      payload.Resume,
			query:       payload.Query,
			control:     payload.Control,
			durationUs:  payload.DurationUs,
			waitedMs:    payload.WaitedMs,
			rpcErrBytes: payload.RPCErrorBytes,
			incomplete:  payload.Incomplete,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return sum, items, nil
}

func tableHasColumns(ctx context.Context, tx *sql.Tx, table string, required ...string) (bool, error) {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	present := map[string]bool{}
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		present[strings.ToLower(name)] = true
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, req := range required {
		if !present[strings.ToLower(req)] {
			return false, nil
		}
	}
	return true, nil
}

func normalizeMCPJob(r rawMCPJobRow, boundWorker, workerWorkspace string) NormalizedJob {
	ws := workerWorkspace
	if ws == "" {
		ws = "mcp"
	}
	actor := nonEmpty(r.actor, "unknown")
	node := nonEmpty(r.node, "local")
	scope := ws + "|" + actor + "|" + node
	if boundWorker != "" {
		scope = ws + "|" + boundWorker + "|" + node
	}
	capSeg := sanitizeAtomToken(r.capability, "unknown")
	opSeg := sanitizeAtomToken(r.operation, "call")
	fam := "mcp." + capSeg + "." + opSeg
	dur := int64(0)
	if r.updatedMs >= r.createdMs && r.createdMs > 0 {
		dur = r.updatedMs - r.createdMs
	}
	return NormalizedJob{
		ShortID:     shortJobID(r.id),
		Scope:       scope,
		BoundWorker: boundWorker,
		Actor:       actor,
		Workspace:   ws,
		Node:        node,
		State:       nonEmpty(r.state, "unknown"),
		CreatedMs:   r.createdMs,
		UpdatedMs:   r.updatedMs,
		DurationMs:  dur,
		SpecBytes:   len(r.capability) + len(r.operation),
		ParseKind:   "mcp_rpc",
		Atoms: []ActionAtom{{
			Family:    fam,
			Domain:    "mcp",
			ReadOnly:  isReadOnlyMCPOperation(r.operation),
			RawTarget: r.capability + "/" + r.operation,
		}},
	}
}

func mergeMCPJobsIntoTimeline(shellJobs []NormalizedJob, mcpRows []rawMCPJobRow, bindings map[string]string, snap *SnapshotMeta) []NormalizedJob {
	if len(mcpRows) == 0 {
		return shellJobs
	}
	workerWS := inferWorkerPrimaryWorkspace(shellJobs)
	merged := make([]NormalizedJob, 0, len(shellJobs)+len(mcpRows))
	merged = append(merged, shellJobs...)
	for _, r := range mcpRows {
		worker := bindings[r.id]
		nj := normalizeMCPJob(r, worker, workerWS[worker+"|"+nonEmpty(r.node, "local")])
		snap.TotalJobs++
		if worker != "" {
			snap.BoundJobs++
		} else {
			snap.UnboundJobs++
		}
		if len(nj.Atoms) > 0 {
			snap.RecognizedJobs++
		}
		snap.ByState[nj.State]++
		snap.ByActor[nj.Actor]++
		snap.ByWorkspace[nj.Workspace]++
		snap.ByNode[nj.Node]++
		snap.ByParseKind[nj.ParseKind]++
		merged = append(merged, nj)
	}
	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].CreatedMs != merged[j].CreatedMs {
			return merged[i].CreatedMs < merged[j].CreatedMs
		}
		return merged[i].ShortID < merged[j].ShortID
	})
	return merged
}

func inferWorkerPrimaryWorkspace(jobs []NormalizedJob) map[string]string {
	counts := map[string]map[string]int{}
	for _, j := range jobs {
		if j.BoundWorker == "" || j.Workspace == "" || j.Workspace == "unknown" {
			continue
		}
		key := j.BoundWorker + "|" + j.Node
		if counts[key] == nil {
			counts[key] = map[string]int{}
		}
		counts[key][j.Workspace]++
	}
	out := make(map[string]string, len(counts))
	for key, wsMap := range counts {
		bestWS, bestN := "", 0
		for ws, n := range wsMap {
			if n > bestN || (n == bestN && ws < bestWS) {
				bestWS, bestN = ws, n
			}
		}
		if bestWS != "" {
			out[key] = bestWS
		}
	}
	return out
}

func isHighRetryMetric(execute, resume, failed uint64) bool {
	return failed >= 3 || (resume >= 6 && resume >= max(execute*3, 6))
}

func sanitizeAtomToken(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < 48; i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return fallback
	}
	return b.String()
}

func isReadOnlyMCPOperation(op string) bool {
	lower := strings.ToLower(strings.TrimSpace(op))
	for _, kw := range []string{"list", "get", "read", "search", "describe", "inspect", "status", "inbox", "board", "self", "query"} {
		if lower == kw || strings.HasPrefix(lower, kw+"_") || strings.HasSuffix(lower, "_"+kw) || strings.HasSuffix(lower, "/"+kw) {
			return true
		}
	}
	return false
}

func mineMCPAndRouteFriction(jobs []NormalizedJob, views Views, routeRows []rawRouteTaskMetric, bindings map[string]string) (CandidateCard, bool) {
	observed := newEvidence()
	var evidence []string
	mcpFailed := 0
	mcpBursts := 0
	topMCPFam := ""
	topMCPCount := 0
	for fam, bCount := range views.Friction.BurstsByFamily {
		if strings.HasPrefix(fam, "mcp.") {
			mcpBursts += bCount
			if bCount > topMCPCount || (bCount == topMCPCount && fam < topMCPFam) {
				topMCPFam, topMCPCount = fam, bCount
			}
		}
	}
	for i, j := range jobs {
		if j.ParseKind != "mcp_rpc" {
			continue
		}
		isBurstFam := topMCPFam != "" && hasFamily(j, topMCPFam)
		if j.failed() || isBurstFam {
			observed.add(i, j)
			if j.failed() {
				mcpFailed++
			}
			if len(evidence) < 5 {
				evidence = append(evidence, j.ShortID)
			}
		}
	}

	var candRoute CandidateRouteMetrics
	candRoute.ModelTokens = "unknown"
	scopes := map[string]bool{}
	for k := range observed.scopes {
		scopes[k] = true
	}
	for _, r := range routeRows {
		if !isHighRetryMetric(r.execute, r.resume, r.failed) {
			continue
		}
		candRoute.MatchedHandles++
		candRoute.Calls += r.calls
		candRoute.FailedCalls += r.failed
		candRoute.ResumeCalls += r.resume
		candRoute.DurationUs += r.durationUs
		candRoute.WaitedMs += r.waitedMs
		w := bindings[r.handle]
		if w != "" {
			scopes["route|"+w+"|"+r.node] = true
			observed.workers[w] = true
		} else {
			scopes["route|"+r.actor+"|"+r.node] = true
		}
		if len(evidence) < 6 {
			evidence = append(evidence, shortJobID(r.handle))
		}
	}

	totalSignals := mcpBursts + mcpFailed + candRoute.MatchedHandles
	if totalSignals == 0 || (mcpBursts == 0 && mcpFailed < 2 && candRoute.MatchedHandles < 2) {
		return CandidateCard{}, false
	}

	repSteps := []string{"mcp.rpc_call", "io.resume_poll_or_retry"}
	if topMCPFam != "" {
		repSteps = []string{topMCPFam, "repeat_or_resume"}
	}
	var routePtr *CandidateRouteMetrics
	if candRoute.MatchedHandles > 0 {
		routePtr = &candRoute
	}

	return CandidateCard{
		Fingerprint:         candidateFingerprint("mcp_route.burst_and_retry_friction"),
		BehaviorFamily:      "mcp_route.burst_and_retry_friction",
		Title:               "MCP 规范操作连跳与长任务轮询/失败重试摩擦归因",
		Direction:           "negative_friction",
		EvidenceGrade:       "E1",
		RecommendedTier:     "L2_simplify",
		TierRationale:       fmt.Sprintf("联合观测到 MCP 连跳突发 %d 段、MCP 失败任务 %d 次、高重试/轮询句柄 %d 个（resume=%d, failed=%d）；优先通过 yield_ms 终态等待与参数校验降噪，严禁扩充公共原语", mcpBursts, mcpFailed, candRoute.MatchedHandles, candRoute.ResumeCalls, candRoute.FailedCalls),
		SupportSamples:      max(observed.cost.ObservedJobs+candRoute.MatchedHandles, totalSignals),
		DistinctScopes:      max(len(scopes), 1),
		DistinctWorkers:     len(observed.workers),
		RepresentativeSteps: repSteps,
		EvidenceShortIDs:    evidence,
		ReverseLookup: []ReverseLookupHit{{
			Layer:   "L2_simplify",
			AssetID: `io(stream="status",yield_ms=15000) + catalog/inspect`,
			Status:  "sufficient",
			Summary: "长任务终态等待应复用 yield_ms 阻塞等待而非高频短轮询；参数报错优先走 catalog/inspect 核对输入 schema",
		}},
		Cost:         observed.cost,
		RouteMetrics: routePtr,
		Counterexamples: []CounterexampleNote{{
			Rule:        "host_token_non_fabrication",
			Disposition: "explicit_unknown",
			Reason:      "route_task_metrics 仅记录网关实测帧数、重试与等待毫秒，宿主侧未暴露的模型 Token 消耗严格保持 unknown",
		}},
	}, true
}

package capmine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestMCPJobsTimelineAndRouteTaskMetricsIntegration(t *testing.T) {
	dbPath := createFixtureDB(t)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}

	// Upgrade mcp_jobs to real schema and create route_task_metrics.
	_, err = db.Exec(`
		DROP TABLE mcp_jobs;
		CREATE TABLE mcp_jobs(
			id TEXT PRIMARY KEY,
			actor TEXT NOT NULL DEFAULT '',
			node TEXT NOT NULL DEFAULT 'local',
			capability TEXT NOT NULL DEFAULT '',
			operation TEXT NOT NULL DEFAULT '',
			revision INTEGER NOT NULL DEFAULT 1,
			request_id TEXT NOT NULL DEFAULT '',
			fingerprint TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL DEFAULT 'succeeded',
			created INTEGER NOT NULL,
			updated INTEGER NOT NULL,
			result BLOB,
			error TEXT NOT NULL DEFAULT ''
		);
		CREATE TABLE route_task_metrics(
			actor TEXT NOT NULL,
			node TEXT NOT NULL,
			handle TEXT NOT NULL,
			metrics TEXT NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY(actor, node, handle)
		);
	`)
	if err != nil {
		t.Fatal(err)
	}

	// Seed 1 shell job in workspace "magterm" for worker gemini#21 so worker timeline workspace resolves to "magterm".
	insertJob(t, db, "sh0000000001", "magterm", "gemini", "local", "gemini#21", "succeeded", 0, 1000, 1200, "git status -sb", nil)

	// Seed 3 consecutive bound MCP calls in the same worker timeline (gemini#21) + 1 unbound failed MCP call.
	for i, ts := range []int64{2000, 2500, 3000} {
		id := "mcpjob-burst-0" + string(rune('1'+i))
		if _, err := db.Exec(`INSERT INTO mcp_jobs(id,actor,node,capability,operation,state,created,updated,error) VALUES(?,?,?,?,?,?,?,?,?)`,
			id, "gemini", "local", "mcp-cloud", "DescribeInstances", "succeeded", ts, ts+150, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO collab_task_bindings(task_id,worker_id) VALUES(?,?)`, id, "gemini#21"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO mcp_jobs(id,actor,node,capability,operation,state,created,updated,error) VALUES(?,?,?,?,?,?,?,?,?)`,
		"mcpjob-unbound-err1", "chatgpt", "local", "mcp-cloud", "MutateBucket", "failed", 3200, 3400, "invalid param"); err != nil {
		t.Fatal(err)
	}

	// Seed route_task_metrics: 1 normal task handle and 2 high-retry/polling handles.
	_, err = db.Exec(`
		INSERT INTO route_task_metrics(actor,node,handle,metrics,updated_at) VALUES
		('gemini','local','sh0000000001','{"calls":2,"failed":0,"execute":1,"resume":1,"duration_us":15000,"waited_ms":100}',1250),
		('gemini','local','ch_poll_heavy_01','{"calls":14,"failed":1,"execute":1,"resume":12,"duration_us":95000,"waited_ms":18000,"rpc_error_bytes":128}',3500),
		('chatgpt','local','job_fail_heavy_02','{"calls":5,"failed":4,"execute":4,"resume":1,"duration_us":45000,"waited_ms":500,"rpc_error_bytes":512}',3600);
	`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	beforeBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeHash := sha256.Sum256(beforeBytes)

	rep, err := Mine(context.Background(), ScanOptions{DBPath: dbPath, Workspace: "magterm"})
	if err != nil {
		t.Fatal(err)
	}

	// Strict read-only invariant (A01).
	afterBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(afterBytes) != beforeHash {
		t.Fatal("read-only Mine() mutated SQLite file")
	}

	// Verify snapshot counts include 1 shell job + 4 mcp_jobs = 5 total (4 bound, 1 unbound).
	if rep.Snapshot.TotalJobs != 5 || rep.Snapshot.BoundJobs != 4 || rep.Snapshot.UnboundJobs != 1 {
		t.Fatalf("unexpected snapshot totals: %+v", rep.Snapshot)
	}
	if rep.Snapshot.MCPJobsCount == nil || *rep.Snapshot.MCPJobsCount != 4 || rep.Snapshot.ByParseKind["mcp_rpc"] != 4 {
		t.Fatalf("unexpected mcp_jobs count/parse_kind: %+v", rep.Snapshot)
	}
	if rep.Views.DomainObjects.ByDomainJobs["mcp"] != 4 {
		t.Fatalf("expected 4 mcp domain jobs, got %+v", rep.Views.DomainObjects.ByDomainJobs)
	}

	// Verify bound worker MCP burst folded cleanly on magterm|gemini#21|local timeline while unbound failed MCP stayed separate.
	if rep.Views.Friction.BurstsByFamily["mcp.mcp-cloud.DescribeInstances"] != 1 {
		t.Fatalf("expected 1 bound MCP burst, got %+v", rep.Views.Friction)
	}
	if !strings.HasPrefix(rep.Views.Friction.TopBursts[0].Scope, "unknown@local(gemini#21)") {
		t.Fatalf("expected MCP burst to preserve worker but not guess workspace, got %q", rep.Views.Friction.TopBursts[0].Scope)
	}

	// Verify route_task_metrics summary & unknown model token discipline (A09).
	rm := rep.Snapshot.RouteMetrics
	if rm == nil || rm.TaskHandles != 3 || rm.TotalCalls != 21 || rm.ResumeCalls != 14 || rm.FailedCalls != 5 || rm.HighRetryTasks != 2 || rm.ModelTokens != "unknown" || rm.CounterBasis != "retained_handle_lifetime" || rm.WindowDelta != "unknown" || rm.BoundHandles != 1 {
		t.Fatalf("unexpected route_task_metrics summary: %+v", rm)
	}

	// Verify candidate detector surfaced mcp_route.burst_and_retry_friction with explicit unknown tokens.
	var found *CandidateCard
	for i := range rep.Candidates {
		if rep.Candidates[i].BehaviorFamily == "mcp_route.burst_and_retry_friction" {
			found = &rep.Candidates[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected mcp_route.burst_and_retry_friction candidate in %+v", rep.Candidates)
	}
	if found.Cost.TokenCost != "unknown" || found.RouteMetrics == nil || found.RouteMetrics.ModelTokens != "unknown" || found.RouteMetrics.MatchedHandles != 2 {
		t.Fatalf("unexpected candidate cost/route metrics: %+v (%+v)", found.Cost, found.RouteMetrics)
	}

	md := FormatMarkdown(rep)
	if !strings.Contains(md, "路由与长任务观测") || !strings.Contains(md, "宿主 Token `unknown`") {
		t.Fatalf("markdown missing route metrics summary:\n%s", md)
	}
}

func TestRouteTaskMetricsMalformedJSONFailsLoudly(t *testing.T) {
	dbPath := createFixtureDB(t)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Missing route_task_metrics in base fixture should be recorded in UnavailableSources, not fail.
	rep0, err := Mine(context.Background(), ScanOptions{DBPath: dbPath})
	if err != nil || !slices.Contains(rep0.Snapshot.UnavailableSources, "route_task_metrics") || rep0.Snapshot.RouteMetrics != nil {
		t.Fatalf("expected missing route_task_metrics in UnavailableSources, got %+v (err=%v)", rep0.Snapshot, err)
	}

	// Corrupt JSON in existing route_task_metrics must fail instead of silently reporting zero.
	_, err = db.Exec(`
		CREATE TABLE route_task_metrics(actor TEXT, node TEXT, handle TEXT, metrics TEXT, updated_at INTEGER);
		INSERT INTO route_task_metrics VALUES('gemini','local','h1','{not-json',1000);
	`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	if _, err := Mine(context.Background(), ScanOptions{DBPath: dbPath}); err == nil {
		t.Fatal("expected broken route_task_metrics JSON to fail loudly")
	}
}

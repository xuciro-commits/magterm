package gateway

import (
	"context"
	"testing"

	"magterm/internal/engine"
)

func TestCatalogNaturalOperationIntent(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.NewClient(engine.Admin, "agent", "test"); err != nil {
		t.Fatal(err)
	}
	p := engine.Principal{Name: "agent", Workspace: "test"}
	for _, tc := range []struct{ query, want string }{
		{"刚才的命令已经结束，如何读取完整输出并避免重复执行", "job.resume"},
		{"读取任务输出 续读 日志", "job.resume"},
		{"查看之前任务的日志并回读结果", "job.resume"},
		{"当前设备允许在哪些目录执行命令", "node.discover"},
		{"授权范围 工作区 允许目录", "node.discover"},
		{"查看当前工作区的默认目录和权限范围", "node.discover"},
		{"向任务发送输入文字", "job.input"},
		{"关闭标准输入", "job.eof"},
		{"执行命令", "process.exec"},
		{"取消任务", "job.signal"},
		{"等待任务结束，查询完成状态", "job.status"},
		{"Windows 普通命令超时后，如何确认子进程真的停止", "job.status"},
		{"验证码", "human.ask"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			rep, err := catalogDispatch(context.Background(), s, p, catalogRequest{Action: "search", Query: tc.query, Limit: 5})
			if err != nil {
				t.Fatal(err)
			}
			page := decodeCatalogPage(t, rep)
			if len(page.Items) == 0 || page.Items[0].ID != tc.want {
				t.Fatalf("wanted %s as first hit, got %+v", tc.want, page.Items)
			}
		})
	}
}

func TestCatalogScopedExecutionHelp(t *testing.T) {
	s, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	workspace, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "test", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.NewClient(engine.Admin, "agent", "test"); err != nil {
		t.Fatal(err)
	}
	p := engine.Principal{Name: "agent", Workspace: "test"}
	ctx := context.Background()
	d := Local(s, p)
	page := decodeCatalogPage(t, reliabilityCall(t, d, ctx, "nodes", map[string]any{
		"action": "search", "node": "local", "query": "当前设备允许在哪些目录执行命令",
	}))
	if len(page.Items) == 0 || page.Items[0].ID != "node.discover" {
		t.Fatalf("missing first scoped execution help: %+v", page.Items)
	}
	rep := reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "inspect", "node": "local", "id": page.Items[0].ID})
	if rep.Structured["canonical_id"] != "node.discover" {
		t.Fatalf("scoped help did not resolve: %+v", rep)
	}
	rep = reliabilityCall(t, d, ctx, "nodes", map[string]any{"action": "discover", "node": "local"})
	if scope, ok := rep.Structured["execution_scope"].(executionScope); !ok || scope.DefaultCwd != workspace.Root {
		t.Fatalf("actual execution scope: %+v", rep.Structured)
	}
	grants := engine.DefaultClientGrants()
	grants.AllowedNodes = []string{}
	if err = s.EditClientWithGrants(engine.Admin, p.Name, p.Name, p.Workspace, &grants); err != nil {
		t.Fatal(err)
	}
	_, err = catalogDispatch(ctx, s, p, catalogRequest{Action: "inspect", Node: "local", ID: "node.discover"})
	if err == nil {
		t.Fatal("scoped help survived revocation")
	}
}

func TestCatalogNaturalOperationIntentPreservesAssetAndExactLookup(t *testing.T) {
	items := append([]catalogItem(nil), helpProjection()...)
	items = append(items, catalogItem{Kind: "asset", ID: "asset:repo-ci-snapshot", Title: "仓库、CI 与 Release 只读快照", Summary: "同一调用返回工作树、精确提交、CI 与发布状态，不执行 fetch、push、构建或发布", Terms: "仓库 当前提交 CI Release 发版 状态 精确提交 发布状态"})
	for _, tc := range []struct{ query, want string }{
		{"查看当前提交对应的 CI 和正式发版状态，不能误认其他提交", "asset:repo-ci-snapshot"},
		{"job.input", "job.input"},
		{"job.resume", "job.resume"},
		{"node.discover", "node.discover"},
	} {
		ranked := catalogRank(items, tc.query)
		if len(ranked) == 0 || ranked[0].ID != tc.want {
			t.Fatalf("%q wanted %s got %+v", tc.query, tc.want, ranked)
		}
	}
}

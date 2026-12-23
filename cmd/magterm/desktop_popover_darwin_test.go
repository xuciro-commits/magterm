//go:build darwin

package main

import (
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/gateway"
)

func TestTrayViewModelProjectionAndSorting(t *testing.T) {
	now := time.Unix(1798003000, 0)
	relayEndpoint := "relay-mcp-endpoint-fixture"
	localEndpoint := "local-mcp-endpoint-fixture"
	snap := traySnapshot{
		FetchedAt:          now,
		DaemonReady:        true,
		Version:            "1.2.38",
		Gate:               gateway.HumanGateStatus{},
		PendingAsks:        0,
		OwnerUnacked:       2,
		OwnerAwaitingReply: 1,
		Runtime: engine.RuntimeSummary{
			ActiveJobs:    3,
			ActiveSession: 1,
		},
		Bridges: []gateway.AgentBridgeView{
			{Kind: "relay", Label: "公网中继 MCP 桥", BaseURL: relayEndpoint, Online: true},
			{Kind: "local", Label: "本机直连", BaseURL: localEndpoint, Online: true},
		},
		ActiveRemote:     2,
		TotalNodes:       2,
		OnlineNodes:      2,
		RemoteNodeLabels: []string{"M6 MacServer"},
		Workers: []engine.CollabWorker{
			{ID: "gemini#1", Actor: "gemini", State: "idle", Role: "历史归档", Cwd: "/Users/ciro/Developer/xirang", LastSeenAt: 100},
			{ID: "remote-mcp#21", Actor: "remote-mcp", State: "running", Role: "状态栏重构", Cwd: "/Users/ciro/Developer/magterm", LastCommand: "make test", LastSeenAt: 300},
			{ID: "claude-code#2", Actor: "claude-code", State: "active", OwnerAlias: "主刀后端", Cwd: "/Users/ciro/Developer/magterm", QueuedCount: 3, LastSeenAt: 200},
			{ID: "codex#3", Actor: "codex", State: "offline", LastSeenAt: 400},
			{ID: "chatgpt#4", Actor: "chatgpt", State: "active", DismissedAt: 500, LastSeenAt: 500},
		},
	}

	vm := buildTrayViewModel(snap, now, time.Time{})
	if vm.VersionBadge != "v1.2.38" {
		t.Fatalf("VersionBadge = %q, want v1.2.38", vm.VersionBadge)
	}
	if vm.StatusTone != "green" || !strings.Contains(vm.StatusText, "防休眠护航中") {
		t.Fatalf("unexpected status %s / %q", vm.StatusTone, vm.StatusText)
	}
	if !vm.HasAlert || vm.AlertPanel != "collab" || !strings.Contains(vm.AlertTitle, "2 条") {
		t.Fatalf("expected owner inbox alert to collab, got %+v", vm)
	}
	if vm.GateTile.Tone != "green" || vm.GateTile.NextOp != "pause" {
		t.Fatalf("unexpected GateTile: %+v", vm.GateTile)
	}
	if vm.NetTile.Tone != "blue" || vm.NetTile.Title != "公网中继在线" || !strings.Contains(vm.NetTile.Subtitle, "M6") {
		t.Fatalf("unexpected NetTile: %+v", vm.NetTile)
	}
	if vm.PreferredMCPURL != relayEndpoint || vm.CopyLabel != "复制公网 MCP" {
		t.Fatalf("unexpected MCP copy projection: url=%q label=%q", vm.PreferredMCPURL, vm.CopyLabel)
	}
	if !vm.RunningActive || !strings.Contains(vm.RunningText, "2 条命令 · 1 个终端运行中") {
		t.Fatalf("unexpected RunningText: %q", vm.RunningText)
	}
	if len(vm.Workers) != 3 {
		t.Fatalf("len(Workers) = %d, want 3: %+v", len(vm.Workers), vm.Workers)
	}
	if vm.Workers[0].ID != "remote-mcp#21" || vm.Workers[0].BadgeText != "运行中" || !strings.Contains(vm.Workers[0].Subtitle, "magterm · 执行 make test") {
		t.Fatalf("unexpected top worker: %+v", vm.Workers[0])
	}
	if vm.Workers[1].ID != "claude-code#2" || vm.Workers[1].BadgeText != "3 待收" || vm.Workers[1].Tone != "amber" || !strings.Contains(vm.Workers[1].Title, "主刀后端") {
		t.Fatalf("unexpected second worker: %+v", vm.Workers[1])
	}
	if vm.Workers[2].ID != "gemini#1" || vm.Workers[2].BadgeText != "闲置" || vm.Workers[2].Tone != "muted" {
		t.Fatalf("unexpected third worker: %+v", vm.Workers[2])
	}

	vmCopied := buildTrayViewModel(snap, now, now.Add(time.Second))
	if !vmCopied.CopyCopied || vmCopied.CopyLabel != "已复制地址" {
		t.Fatalf("expected copied state, got %+v", vmCopied)
	}
}

func TestTrayViewModelGateAndOfflineStates(t *testing.T) {
	now := time.Unix(1798003100, 0)

	stopped := buildTrayViewModel(traySnapshot{
		DaemonReady: true,
		Version:     "1.2.38",
		Gate:        gateway.HumanGateStatus{Stopped: true},
		PendingAsks: 1,
	}, now, time.Time{})
	if stopped.StatusTone != "red" || stopped.GateTile.NextOp != "allow" || stopped.StopButtonOp != "allow" || stopped.StopButtonTone != "green" {
		t.Fatalf("unexpected stopped gate projection: %+v", stopped)
	}
	if stopped.TrayBadgeText != " 1" || !stopped.HasAlert || stopped.AlertPanel != "clients" {
		t.Fatalf("expected pending ask badge & clients alert, got badge=%q alert=%+v", stopped.TrayBadgeText, stopped)
	}

	offline := buildTrayViewModel(traySnapshot{
		DaemonReady: false,
		Version:     "1.2.38",
	}, now, time.Time{})
	if offline.StatusTone != "red" || !offline.HasAlert || offline.AlertOp != "start_daemon" {
		t.Fatalf("expected daemon start alert when offline, got %+v", offline)
	}
}

func TestDesktopNavIntentConsumeAndExpiry(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Unix(1798003200, 0)
	if err := savePendingDesktopNav(dir, "collab", "", t0); err != nil {
		t.Fatal(err)
	}
	got, ok := consumePendingDesktopNav(dir, t0.Add(2*time.Second))
	if !ok || got.Panel != "collab" {
		t.Fatalf("expected collab intent, got ok=%v %+v", ok, got)
	}
	if _, ok2 := consumePendingDesktopNav(dir, t0.Add(3*time.Second)); ok2 {
		t.Fatal("expected intent to be single-use")
	}

	if err := savePendingDesktopNav(dir, "capabilities", "system", t0); err != nil {
		t.Fatal(err)
	}
	if _, okExpired := consumePendingDesktopNav(dir, t0.Add(20*time.Second)); okExpired {
		t.Fatal("expected expired nav intent to be ignored")
	}
}

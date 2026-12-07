package gateway

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/endpoint"
	"magterm/internal/engine"
)

func TestIssue38_EmergencyStopWaitsForInFlightAndReturnsStructuredRemoteReceipts(t *testing.T) {
	t.Run("WaitsDeterministicallyForInFlightHandlerExit", func(t *testing.T) {
		st, _ := openCollabTestEnv(t)
		var handlerActive atomic.Bool
		entered := make(chan struct{})

		go func() {
			dctx, finish := RegisterInFlightDispatch(context.Background(), st)
			defer finish()
			handlerActive.Store(true)
			close(entered)
			<-dctx.Done()
			// Simulate 85ms cleanup (> former 40ms blind sleep, < 500ms drain cap).
			time.Sleep(85 * time.Millisecond)
			handlerActive.Store(false)
		}()

		<-entered
		view, err := ControlHumanGate(st, "stop")
		if err != nil || !view.Stopped {
			t.Fatalf("expected stopped=true without error, got %+v err=%v", view, err)
		}
		if handlerActive.Load() {
			t.Fatal("ControlHumanGate(stop) returned before 85ms in-flight handler finished exiting")
		}
	})

	t.Run("NativeEndpointStopAndLegacyFormatDriftReceipts", func(t *testing.T) {
		st, _ := openCollabTestEnv(t)

		// Node 1: real v1.2.32 magterm-agent endpoint with native POST /api/v1/human-gate!
		runner := endpoint.NewRunner(t.TempDir())
		t.Cleanup(func() { runner.CloseAll() })
		j, err := runner.Start(endpoint.JobSpec{Actor: "owner", Command: "sleep 30", Mode: "stream"})
		if err != nil {
			t.Fatal(err)
		}
		agentSrv := httptest.NewServer(endpoint.NewHandler(runner, nil))
		defer agentSrv.Close()

		// Node 2: legacy 404 endpoint with drifted jobs/session format (`job=<id>` & `id=<sid> kind=session`).
		var legacyKills, legacyCloses atomic.Int32
		legacySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/human-gate":
				http.NotFound(w, r)
			case "/api/v1/tools/jobs":
				write(w, 200, ToolReply{Text: "job=j_drift_1 state=running pid=9001"})
			case "/api/v1/tools/io":
				legacyKills.Add(1)
				write(w, 200, ToolReply{Text: "killed"})
			case "/api/v1/tools/session":
				var args map[string]any
				_ = json.NewDecoder(r.Body).Decode(&args)
				if args["action"] == "list" {
					write(w, 200, ToolReply{Text: "id=s_drift_1 kind=session state=running"})
					return
				}
				if args["action"] == "close" {
					legacyCloses.Add(1)
				}
				write(w, 200, ToolReply{Text: "closed"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer legacySrv.Close()

		// Node 3: closed unreachable TCP port -> must report Stopped=false & non-empty Error in RemoteReceipts!
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		deadAddr := "http://" + ln.Addr().String()
		_ = ln.Close()

		for _, nc := range []engine.NodeCreate{
			{Name: "native-agent", Mode: "direct", URL: agentSrv.URL, Token: "test-token-native-123"},
			{Name: "legacy-drifted", Mode: "direct", URL: legacySrv.URL, Token: "test-token-legacy-123"},
			{Name: "dead-node", Mode: "direct", URL: deadAddr, Token: "test-token-dead-123"},
		} {
			if _, err := st.AddNode(engine.Admin, nc); err != nil {
				t.Fatal(err)
			}
		}

		view, err := ControlHumanGate(st, "stop")
		if err != nil {
			t.Fatal(err)
		}
		if len(view.RemoteReceipts) != 3 {
			t.Fatalf("expected 3 remote stop receipts, got %+v", view.RemoteReceipts)
		}
		byNode := map[string]RemoteStopReceipt{}
		for _, r := range view.RemoteReceipts {
			byNode[r.Node] = r
		}
		if r1 := byNode["native-agent"]; !r1.Stopped || !r1.Native || r1.CancelledJobs != 1 || j.Active() {
			t.Fatalf("expected native-agent stopped with cancelled_jobs=1, got %+v active=%v", r1, j.Active())
		}
		if r2 := byNode["legacy-drifted"]; !r2.Stopped || r2.CancelledJobs != 1 || r2.ClosedSessions != 1 || legacyKills.Load() != 1 || legacyCloses.Load() != 1 {
			t.Fatalf("expected legacy-drifted fallback kills=1 closes=1, got %+v", r2)
		}
		if r3 := byNode["dead-node"]; r3.Stopped || r3.Error == "" {
			t.Fatalf("expected dead-node receipt Stopped=false with error detail, got %+v", r3)
		}
	})
}

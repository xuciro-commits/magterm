package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestMobileWorkerCallsLiveInProgressAndCompletedViaHTTP(t *testing.T) {
	st, rawWs := openCollabTestEnv(t)
	wsDir, _ := filepath.EvalSymlinks(rawWs)
	p := reliabilityClient(t, st, "gemini")
	d := Local(st, p)
	ctx := v2Context("mob-live-worker-calls")

	// Enroll worker via checkin.
	chk := reliabilityCall(t, d, ctx, "exec", map[string]any{
		"capability": "collab",
		"operation":  "checkin",
		"arguments":  map[string]any{"role": "手机工牌测试"},
	})
	workerID := extractHeaderToken(chk.Text, "worker=")
	if workerID == "" {
		t.Fatalf("expected worker, got %s", chk.Text)
	}

	// Pair a simulated mobile client against mountMobileCompanionRoutes.
	mux := http.NewServeMux()
	mountMobileCompanionRoutes(mux, st, "http://127.0.0.1:18780")
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mobileMu.Lock()
	pin := ensureMobilePairWindowLocked(st.Dir, true).PinCode
	mobileMu.Unlock()
	pairResp, err := http.Post(srv.URL+"/m/api/pair", "application/json", strings.NewReader(`{"code":"`+pin+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	var paired struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(pairResp.Body).Decode(&paired)
	_ = pairResp.Body.Close()
	if paired.Token == "" {
		t.Fatal("missing mobile token")
	}

	fetchWorkerCalls := func() []engine.WorkerCallCard {
		t.Helper()
		req, _ := http.NewRequest("GET", srv.URL+"/m/api/worker-calls?id="+url.QueryEscape(workerID)+"&limit=20", nil)
		req.Header.Set("Authorization", "Bearer "+paired.Token)
		resp, rErr := http.DefaultClient.Do(req)
		if rErr != nil {
			t.Fatal(rErr)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
		var out struct {
			Calls []engine.WorkerCallCard `json:"calls"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Calls
	}

	// Launch a blocking 1.2s exec in a goroutine and verify it is visible WHILE RUNNING!
	doneCh := make(chan ToolReply, 1)
	go func() {
		rep := reliabilityCall(t, d, ctx, "exec", map[string]any{
			"cwd":       wsDir,
			"task":      "运行实时回归",
			"done":      "输出完成且退出码为0",
			"timeout_s": 30,
			"yield_ms":  4000,
			"command":   "printf 'LIVE_PART_1\n'; printf 'ERR_PART_1\n' >&2; sleep 0.8; printf 'LIVE_PART_2\n'",
		})
		doneCh <- rep
	}()

	var sawRunning bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		calls := fetchWorkerCalls()
		for _, c := range calls {
			if c.Task == "运行实时回归" && c.Active {
				if c.Done == "输出完成且退出码为0" && c.Cwd == wsDir && c.TimeoutS != nil && *c.TimeoutS == 30 && c.YieldMs != nil && *c.YieldMs == 4000 && strings.Contains(c.Command, "LIVE_PART_1") {
					sawRunning = true
					break
				}
			}
		}
		if sawRunning {
			break
		}
		time.Sleep(35 * time.Millisecond)
	}
	if !sawRunning {
		t.Fatalf("expected in-progress call to be visible before completion; got %+v", fetchWorkerCalls())
	}

	<-doneCh
	finalCalls := fetchWorkerCalls()
	var target *engine.WorkerCallCard
	for i := range finalCalls {
		if finalCalls[i].Task == "运行实时回归" {
			target = &finalCalls[i]
			break
		}
	}
	if target == nil {
		t.Fatalf("completed call missing: %+v", finalCalls)
	}
	if target.Active || target.ExitCode == nil || *target.ExitCode != 0 {
		t.Fatalf("expected completed Exit 0, got %+v", *target)
	}
	if !strings.Contains(target.Stdout, "LIVE_PART_1") || !strings.Contains(target.Stdout, "LIVE_PART_2") || !strings.Contains(target.Stderr, "ERR_PART_1") {
		t.Fatalf("expected separated stdout & stderr, got stdout=%q stderr=%q", target.Stdout, target.Stderr)
	}
	if strings.Contains(target.Stdout, "ERR_PART_1") || strings.Contains(target.Stderr, "LIVE_PART_1") {
		t.Fatalf("stdout and stderr mixed together: stdout=%q stderr=%q", target.Stdout, target.Stderr)
	}

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/m/api/worker-calls/output?wid="+url.QueryEscape(workerID)+
		"&job="+url.QueryEscape(target.ID)+"&cursor=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+paired.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var output engine.WorkerCallOutputChunk
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&output) != nil ||
		output.Stdout != target.Stdout || output.Stderr != target.Stderr || output.NextCursor != target.NextCursor ||
		output.State != "succeeded" || output.Active || output.ExitCode == nil || *output.ExitCode != 0 {
		t.Fatalf("unexpected mobile continuation: %+v, HTTP %d", output, resp.StatusCode)
	}
}

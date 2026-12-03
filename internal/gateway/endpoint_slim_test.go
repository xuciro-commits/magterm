package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"magterm/internal/endpoint"
	"magterm/internal/engine"
	"magterm/internal/relay"
)

func TestPureEndpointZeroSQLiteE2EEAndRoleBoundary(t *testing.T) {
	hub := relay.NewHub()
	relaySrv := httptest.NewServer(hub.HTTPHandler("1.2.10"))
	defer relaySrv.Close()

	ctrlDir := t.TempDir()
	ctrlStore, err := engine.Open(ctrlDir)
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlStore.Close()
	if err := ctrlStore.SetRelayAddress(relaySrv.URL); err != nil {
		t.Fatal(err)
	}
	gw := Server{Store: ctrlStore}

	// 1. Gateway-role credentials MUST be rejected by Pure Endpoint!
	gwBundle, err := gw.MintRelayJoinWithRole(engine.Admin, "sub-gw", "子网关", "gateway", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := endpoint.SaveBundle(t.TempDir(), gwBundle["bundle"].(string)); err == nil || !strings.Contains(err.Error(), "拒绝加载网关角色凭证") {
		t.Fatalf("expected pure endpoint to reject gateway role bundle, got err=%v", err)
	}

	// 2. Terminal-role credentials connect over E2EE mTLS to Gateway and execute real PTY + non-PTY + Web UI REST + self-uninstall!
	epMinted, err := gw.MintRelayJoinWithRole(engine.Admin, "slim-ep", "超轻受控端", "terminal", "", "")
	if err != nil {
		t.Fatal(err)
	}
	epDir := t.TempDir()
	if _, err := endpoint.SaveBundle(epDir, epMinted["bundle"].(string)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	uninstalled := make(chan bool, 1)
	runner := endpoint.NewRunner(epDir)
	go endpoint.RunDaemonLoop(ctx, runner, func(_ bool) string {
		_ = endpoint.RemoveBundle(epDir)
		select {
		case uninstalled <- true:
		default:
		}
		return "full_uninstall"
	})

	waitForCondition(t, 4*time.Second, func() bool {
		n, e := ctrlStore.Node("slim-ep")
		if e != nil {
			return false
		}
		pctx, pcancel := context.WithTimeout(ctx, time.Second)
		defer pcancel()
		return ctrlStore.ProbeOneNode(pctx, n).Online
	})

	disp := Local(ctrlStore, engine.Admin)

	// Non-PTY exec over E2EE
	repExec, err := disp(ctx, "exec", json.RawMessage(`{"node":"slim-ep","command":"printf SLIM_EXEC_OK"}`))
	if err != nil || !strings.Contains(repExec.Text, "SLIM_EXEC_OK") {
		t.Fatalf("expected SLIM_EXEC_OK over E2EE, got err=%v text=%s", err, repExec.Text)
	}

	// Persistent PTY session over E2EE
	repSess, err := disp(ctx, "session", json.RawMessage(`{"node":"slim-ep","action":"open","command":"printf SLIM_PTY_OK"}`))
	if err != nil || !strings.Contains(repSess.Text, "SLIM_PTY_OK") {
		t.Fatalf("expected SLIM_PTY_OK over persistent PTY E2EE, got err=%v text=%s", err, repSess.Text)
	}

	// Verify Gateway Web UI REST proxy endpoints over E2EE (telemetry, jobs, logs, sessions, io, stop)
	node, err := ctrlStore.Node("slim-ep")
	if err != nil {
		t.Fatal(err)
	}
	rem, err := pinnedRemote(ctrlStore, node, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	telRaw, err := rem.Request(ctx, http.MethodGet, "/api/v1/nodes/telemetry?node=local", nil)
	if err != nil || !strings.Contains(string(telRaw), `"local"`) {
		t.Fatalf("expected /api/v1/nodes/telemetry response, got err=%v body=%s", err, string(telRaw))
	}
	startRaw, err := rem.Request(ctx, http.MethodPost, "/api/v1/jobs", bytes.NewReader([]byte(`{"command":"printf REST_JOB_OK"}`)))
	if err != nil {
		t.Fatalf("POST /api/v1/jobs failed: %v", err)
	}
	var started engine.Job
	if err := json.Unmarshal(startRaw, &started); err != nil || started.ID == "" {
		t.Fatalf("invalid started job view: err=%v raw=%s", err, string(startRaw))
	}
	logsRaw, err := rem.Request(ctx, http.MethodGet, "/api/v1/jobs/"+started.ID+"/logs?cursor=0&wait_ms=2000", nil)
	if err != nil || !strings.Contains(string(logsRaw), "REST_JOB_OK") {
		t.Fatalf("expected REST_JOB_OK from /logs, got err=%v raw=%s", err, string(logsRaw))
	}
	listRaw, err := rem.Request(ctx, http.MethodGet, "/api/v1/jobs", nil)
	if err != nil || !strings.Contains(string(listRaw), started.ID) {
		t.Fatalf("expected job in GET /api/v1/jobs, got err=%v raw=%s", err, string(listRaw))
	}
	sessRaw, err := rem.Request(ctx, http.MethodPost, "/api/v1/sessions", bytes.NewReader([]byte(`{"initial_command":"printf REST_SESS_OK"}`)))
	if err != nil {
		t.Fatalf("POST /api/v1/sessions failed: %v", err)
	}
	var sessChunk engine.StreamChunk
	if err := json.Unmarshal(sessRaw, &sessChunk); err != nil || sessChunk.Job.ID == "" {
		t.Fatalf("invalid session chunk: err=%v raw=%s", err, string(sessRaw))
	}
	ioRaw, err := rem.Request(ctx, http.MethodPost, "/api/v1/jobs/"+sessChunk.Job.ID+"/io", bytes.NewReader([]byte(`{"cursor":0,"wait_ms":1500}`)))
	if err != nil || !strings.Contains(string(ioRaw), "REST_SESS_OK") {
		t.Fatalf("expected REST_SESS_OK from /io, got err=%v raw=%s", err, string(ioRaw))
	}
	if _, err := rem.Request(ctx, http.MethodPost, "/api/v1/jobs/"+sessChunk.Job.ID+"/stop", nil); err != nil {
		t.Fatalf("POST /stop failed: %v", err)
	}

	// Deleting node on Gateway triggers remote self-uninstall on Pure Endpoint!
	res := gw.remoteUninstallBeforeDelete(ctx, node)
	if res != "started" {
		t.Fatalf("expected remoteUninstallBeforeDelete='started', got %q", res)
	}
	select {
	case <-uninstalled:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected self-uninstall callback to fire on pure endpoint")
	}
}

func TestPureEndpointRunnerIdempotencyRingBufferAndActiveSafety(t *testing.T) {
	dir := t.TempDir()
	r := endpoint.NewRunner(dir)
	defer r.CloseAll()

	// 1. 16-way concurrent duplicate request_id MUST spawn strictly once!
	markerFile := filepath.Join(dir, "spawn_count.log")
	var wg sync.WaitGroup
	var jobIDs sync.Map
	var errCount atomic.Int32
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j, err := r.Start(endpoint.JobSpec{
				Actor:     "owner",
				RequestID: "idem-concurrent-1",
				Command:   "printf x >> " + markerFile + " && printf IDEM_DONE",
				Stdin:     []byte("same-stdin"),
				TimeoutS:  10,
			})
			if err != nil {
				errCount.Add(1)
				return
			}
			jobIDs.Store(j.ID, true)
		}()
	}
	wg.Wait()
	if errCount.Load() != 0 {
		t.Fatalf("expected 0 errors on concurrent duplicate request_id, got %d", errCount.Load())
	}
	var uniqueID string
	uniqueCount := 0
	jobIDs.Range(func(k, _ any) bool {
		uniqueID = k.(string)
		uniqueCount++
		return true
	})
	if uniqueCount != 1 {
		t.Fatalf("expected strictly 1 job spawned for concurrent request_id, got %d", uniqueCount)
	}
	j, _ := r.Get("owner", uniqueID)
	r.WaitCompletion(context.Background(), j, 5000)
	b, err := os.ReadFile(markerFile)
	if err != nil || len(b) != 1 {
		t.Fatalf("expected command to execute strictly once (len=1), got len=%d err=%v", len(b), err)
	}

	// 2. Fingerprint must include Stdin and TimeoutS!
	if _, err := r.Start(endpoint.JobSpec{
		Actor:     "owner",
		RequestID: "idem-concurrent-1",
		Command:   "printf x >> " + markerFile + " && printf IDEM_DONE",
		Stdin:     []byte("different-stdin"),
		TimeoutS:  10,
	}); err == nil {
		t.Fatalf("expected error when reusing request_id with different Stdin")
	}
	if _, err := r.Start(endpoint.JobSpec{
		Actor:     "owner",
		RequestID: "idem-concurrent-1",
		Command:   "printf x >> " + markerFile + " && printf IDEM_DONE",
		Stdin:     []byte("same-stdin"),
		TimeoutS:  20,
	}); err == nil {
		t.Fatalf("expected error when reusing request_id with different TimeoutS")
	}

	// 3. Post-exit Cancel & Signal must be safe no-ops and trailing output must be 100% drained!
	if err := r.Signal("owner", uniqueID, "SIGTERM"); err != nil {
		t.Fatalf("expected post-exit Signal no-op, got %v", err)
	}
	if err := r.Cancel("owner", uniqueID); err != nil {
		t.Fatalf("expected post-exit Cancel no-op, got %v", err)
	}
	if j.View().State != "succeeded" {
		t.Fatalf("post-exit Cancel should not overwrite succeeded state, got %s", j.View().State)
	}

	// 4. Bounded 4 MiB ring buffer truncates cleanly without OOM when > 5 MiB is emitted!
	bigJob, err := r.Start(endpoint.JobSpec{
		Actor:   "owner",
		Command: "dd if=/dev/zero bs=65536 count=80 2>/dev/null | tr '\\0' 'A'; printf TAIL_MARKER_END",
	})
	if err != nil {
		t.Fatal(err)
	}
	r.WaitCompletion(context.Background(), bigJob, 10000)
	if !bigJob.View().Truncated {
		t.Fatalf("expected >5 MiB output to mark Truncated=true on 4 MiB ring buffer")
	}
	_, tailBytes, _, _, _, err := r.WaitOutput(context.Background(), "owner", bigJob.ID, -1, 0, 4096)
	if err != nil || !strings.HasSuffix(string(tailBytes), "TAIL_MARKER_END") {
		t.Fatalf("expected tail slice to preserve TAIL_MARKER_END, got err=%v len=%d", err, len(tailBytes))
	}

	// 5. Enforce MaxActiveJobs = 32 capacity limit!
	var sleepers []*endpoint.ManagedJob
	for range endpoint.MaxActiveJobs {
		sj, sErr := r.Start(endpoint.JobSpec{Actor: "owner", Persistent: true})
		if sErr != nil {
			t.Fatalf("unexpected error before MaxActiveJobs: %v", sErr)
		}
		sleepers = append(sleepers, sj)
	}
	if _, overErr := r.Start(endpoint.JobSpec{Actor: "owner", Command: "printf over"}); !errors.Is(overErr, endpoint.ErrCapacity) {
		t.Fatalf("expected ErrCapacity at MaxActiveJobs+1, got %v", overErr)
	}
	r.CloseAll()
	waitForCondition(t, 3*time.Second, func() bool {
		return r.RuntimeInfo().ActiveJobs == 0
	})
	_ = sleepers
}

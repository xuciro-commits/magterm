package authinit

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestAuthorizationStateMachineExitsAndNoReplayOnRestart(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	axState := "not_verified"
	scState := "not_verified"
	selfCheckOK := true

	mockProbe := func() []Item {
		mu.Lock()
		defer mu.Unlock()
		return []Item{
			{ID: "accessibility", Title: "辅助功能", State: axState, Required: true, CanRequest: true},
			{ID: "screen_capture", Title: "屏幕录制", State: scState, Required: true, CanRequest: true},
			{ID: "full_disk_access", Title: "完全磁盘访问", State: "not_verified", Required: false, CanRequest: true},
		}
	}
	mockVerify := func(it Item) bool {
		mu.Lock()
		defer mu.Unlock()
		if it.ID == "screen_capture" {
			return selfCheckOK
		}
		return it.State == "granted"
	}
	var prompts atomic.Int32
	mockReqPerm := func(string) error {
		prompts.Add(1)
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	doneRun := make(chan struct{})
	go func() {
		defer close(doneRun)
		runWithDeps(ctx, dir, 80*time.Millisecond, 25*time.Millisecond, policy{wait: 350 * time.Millisecond, poll: 20 * time.Millisecond}, mockProbe, mockVerify, mockReqPerm)
	}()

	// Wait past the 80ms boot window to prove post-boot requests work purely via in-process Wake (zero steady-state disk polling).
	time.Sleep(120 * time.Millisecond)

	// 1. Concurrent O_EXCL duplicate guard + Skip ('s') on accessibility + Confirm ('Enter') -> pending_restart on screen_capture.
	reqID, err := enqueue(dir, "all")
	if err != nil {
		t.Fatal(err)
	}
	if _, dupErr := enqueue(dir, "all"); dupErr == nil {
		t.Fatal("expected O_EXCL duplicate authorization request rejection")
	}

	waitForCurrent := func(want string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			var rec receipt
			if readJSON(receiptPath(dir), &rec) == nil && rec.ID == reqID && rec.Current == want {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for current=%s", want)
	}

	waitForCurrent("accessibility")
	if err := atomicJSON(skipPath(dir), actionSignal{ID: reqID, Item: "accessibility", Action: "skip"}); err != nil {
		t.Fatal(err)
	}

	waitForCurrent("screen_capture")
	// User toggled switch in System Settings and pressed Enter, while OS preflight still requires daemon restart.
	if err := atomicJSON(skipPath(dir), actionSignal{ID: reqID, Item: "screen_capture", Action: "confirm"}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var rec receipt
		if readJSON(receiptPath(dir), &rec) == nil && rec.ID == reqID && rec.Done {
			if rec.Results["accessibility"] != "skipped" {
				t.Fatalf("expected accessibility=skipped, got %v", rec.Results)
			}
			if rec.Results["screen_capture"] != "pending_restart" {
				t.Fatalf("expected screen_capture=pending_restart, got %v", rec.Results)
			}
			goto phase2
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("timed out waiting for batch 1 completion")

phase2:
	st1 := snapshotWithProbe(dir, mockProbe, false)
	scItem, _ := Find(st1.Items, "screen_capture")
	if scItem.State != "pending_restart" {
		t.Fatalf("expected Snapshot to project pending_restart, got %+v", scItem)
	}

	// 2. Selfcheck failure downgrades granted -> not_verified.
	mu.Lock()
	axState = "granted"
	scState = "granted"
	selfCheckOK = false
	mu.Unlock()
	reqID2, err := enqueue(dir, "all")
	if err != nil {
		t.Fatal(err)
	}
	for time.Now().Before(time.Now().Add(2 * time.Second)) {
		var rec receipt
		if readJSON(receiptPath(dir), &rec) == nil && rec.ID == reqID2 && rec.Done {
			if rec.Results["accessibility"] != "verified" || rec.Results["screen_capture"] != "selfcheck_failed" {
				t.Fatalf("unexpected phase 2 results: %v", rec.Results)
			}
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	st2 := snapshotWithProbe(dir, mockProbe, false)
	scItem2, _ := Find(st2.Items, "screen_capture")
	if scItem2.State != "not_verified" {
		t.Fatalf("expected selfcheck_failed to downgrade granted -> not_verified, got %+v", scItem2)
	}

	cancel()
	<-doneRun

	// 3. Restart anti-replay: an in-progress request interrupted mid-prompt must NOT replay dialogs on restart.
	mu.Lock()
	axState = "not_verified"
	mu.Unlock()
	staleReq := request{ID: "0123456789abcdef0123456789abcdef", Item: "accessibility", Created: time.Now().Unix()}
	if err := os.MkdirAll(dir+"/run", 0700); err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(requestPath(dir), staleReq); err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(receiptPath(dir), receipt{
		ID:      staleReq.ID,
		Current: "accessibility",
		Results: map[string]string{"accessibility": "requesting"},
		Done:    false,
	}); err != nil {
		t.Fatal(err)
	}
	beforePrompts := prompts.Load()
	ctx2, cancel2 := context.WithCancel(context.Background())
	doneRun2 := make(chan struct{})
	go func() {
		defer close(doneRun2)
		runWithDeps(ctx2, dir, 100*time.Millisecond, 20*time.Millisecond, policy{wait: 200 * time.Millisecond, poll: 20 * time.Millisecond}, mockProbe, mockVerify, mockReqPerm)
	}()
	for time.Now().Before(time.Now().Add(2 * time.Second)) {
		if _, err := os.Stat(requestPath(dir)); os.IsNotExist(err) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel2()
	<-doneRun2
	if prompts.Load() != beforePrompts {
		t.Fatalf("expected 0 replayed permission prompts on restart, got delta=%d", prompts.Load()-beforePrompts)
	}
	var afterRestart receipt
	if err := readJSON(receiptPath(dir), &afterRestart); err != nil || !afterRestart.Done || afterRestart.Results["accessibility"] != "interrupted" {
		t.Fatalf("expected interrupted final receipt after restart, got err=%v rec=%+v", err, afterRestart)
	}
}

func TestInitializePipedNonTTYVersusControllingTTYAndOptionalFDA(t *testing.T) {
	dir := t.TempDir()
	mockProbe := func() []Item {
		return []Item{
			{ID: "accessibility", Title: "辅助功能", State: "not_verified", Required: true, CanRequest: true},
			{ID: "full_disk_access", Title: "完全磁盘访问", State: "not_verified", Required: false, CanRequest: true},
		}
	}

	// Case A: Non-interactive pipe without controlling TTY -> skips cleanly without queuing request.
	var nonTTYOut bytes.Buffer
	if err := initializeWithIO(dir, nil, &nonTTYOut, false, mockProbe, time.Second, time.Second); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(nonTTYOut.String(), "非交互安装，跳过系统弹窗") {
		t.Fatalf("unexpected non-TTY output: %s", nonTTYOut.String())
	}
	if _, err := os.Stat(requestPath(dir)); !os.IsNotExist(err) {
		t.Fatal("non-TTY initialize must not enqueue request file")
	}

	// Case B: Controlling TTY fallback active (even under curl|sh) -> processes required item + asks optional FDA.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var requested []string
	var reqMu sync.Mutex
	go runWithDeps(
		ctx,
		dir,
		5*time.Second,
		20*time.Millisecond,
		policy{wait: 2 * time.Second, poll: 20 * time.Millisecond},
		mockProbe,
		func(it Item) bool { return it.State == "granted" },
		func(id string) error {
			reqMu.Lock()
			requested = append(requested, id)
			reqMu.Unlock()
			return nil
		},
	)

	pr, pw := io.Pipe()
	var ttyOut syncBuffer
	errCh := make(chan error, 1)
	go func() {
		errCh <- initializeWithIO(dir, pr, &ttyOut, true, mockProbe, 2*time.Second, 2*time.Second)
	}()

	waitOut := func(sub string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(ttyOut.String(), sub) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %q in output:\n%s", sub, ttyOut.String())
	}

	waitOut("正在申请：辅助功能")
	// User presses Enter -> confirm -> pending_restart
	_, _ = pw.Write([]byte("\n"))

	waitOut("是否顺便开启「完全磁盘访问」")
	// User presses Enter to also open Full Disk Access settings, then Enter again after toggling.
	_, _ = pw.Write([]byte("\n"))
	waitOut("正在申请：完全磁盘访问")
	_, _ = pw.Write([]byte("\n"))
	_ = pw.Close()

	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	reqMu.Lock()
	gotReq := strings.Join(requested, ",")
	reqMu.Unlock()
	if gotReq != "accessibility,full_disk_access" {
		t.Fatalf("expected accessibility,full_disk_access sequence, got %q", gotReq)
	}
	if !strings.Contains(ttyOut.String(), "待重启生效") {
		t.Fatalf("expected pending_restart summary in output:\n%s", ttyOut.String())
	}
}

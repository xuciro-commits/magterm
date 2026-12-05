package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"magterm/internal/engine"
)

// Offered concurrency is not the active-task budget. Preserve bounded
// admission, prove rejection occurs before execution, then prove recovery
// without restarting the gateway or silently replaying rejected commands.
func TestControllerCapacityIsPreDispatchAndRecovers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	st, dir := openCollabTestEnv(t)
	token, err := st.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(Server{Store: st, AdminToken: token}.Handler())
	defer srv.Close()
	release := filepath.Join(dir, "release")
	marker := filepath.Join(dir, "rejected-side-effect")
	waitIdle := func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			var n int
			if err := st.DB.QueryRow("SELECT count(*) FROM jobs WHERE state IN ('starting','running')").Scan(&n); err != nil {
				t.Error(err)
				return
			}
			if n == 0 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Error("fixture tasks did not finish")
	}
	defer func() { _ = os.WriteFile(release, []byte("release"), 0600); waitIdle() }()
	request := func(command string, yield int) (int, map[string]any) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"workspace": "main", "command": command, "yield_ms": yield, "timeout_s": 30})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/tools/exec", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		c := &http.Client{Timeout: 10 * time.Second}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err = json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, out
	}
	for i := 0; i < engine.MaxActive; i++ {
		code, v := request("while [ ! -f release ]; do sleep 0.05; done; printf ADMITTED", 20)
		if code != 200 {
			t.Fatalf("admission %d/%d: %d %v", i, engine.MaxActive, code, v)
		}
	}
	var active int
	if err = st.DB.QueryRow("SELECT count(*) FROM jobs WHERE state IN ('starting','running')").Scan(&active); err != nil || active != engine.MaxActive {
		t.Fatal(active, err)
	}
	code, v := request("printf NEVER > rejected-side-effect", 20)
	if code != http.StatusTooManyRequests || v["effect"] != "none" {
		t.Fatalf("capacity response: %d %v", code, v)
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("rejected command had effect", err)
	}
	var count int
	if err = st.DB.QueryRow("SELECT count(*) FROM jobs").Scan(&count); err != nil || count != engine.MaxActive {
		t.Fatal("rejected job persisted", count, err)
	}
	if err = os.WriteFile(release, []byte("release"), 0600); err != nil {
		t.Fatal(err)
	}
	waitIdle()
	code, v = request("printf ADMISSION_RECOVERED", 3000)
	if code != 200 || !bytes.Contains([]byte(fmt.Sprint(v["text"])), []byte("ADMISSION_RECOVERED")) {
		t.Fatal(code, v)
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("rejected command replayed", err)
	}
}

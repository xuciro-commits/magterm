package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/update"
)

func TestStoragePreservesTaskFactsAndSerializesCleanup(t *testing.T) {
	s, e := engine.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "fixture", Root: t.TempDir()})
	if e != nil {
		t.Fatal(e)
	}
	spec := engine.Spec{Workspace: "fixture", Command: "printf early; sleep 4", RequestID: "live"}
	live, _, e := s.StartWithIdempotency(engine.Admin, spec)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Cancel(engine.Admin, live.ID)
	// Model a long-lived store without spawning a thousand unrelated processes.
	tx, e := s.DB.Begin()
	if e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 1000; i++ {
		id := fmt.Sprintf("%032x", i+1)
		if _, e = tx.Exec("INSERT INTO jobs(id,workspace,actor,spec,state,created,updated) VALUES(?,?,?,?,'succeeded',1,1)", id, "fixture", "admin", `{"workspace":"fixture"}`); e != nil {
			tx.Rollback()
			t.Fatal(e)
		}
		if _, e = tx.Exec("INSERT INTO idempotency_keys(actor,request_id,job_id,created,fingerprint) VALUES(?,?,?,1,'fixture')", "admin", id, id); e != nil {
			tx.Rollback()
			t.Fatal(e)
		}
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, v := range []string{"0.1.0", "0.2.0", "0.3.0", "1.0.0"} {
		d := filepath.Join(s.Dir, "updates", v)
		if e = os.MkdirAll(d, 0700); e != nil {
			t.Fatal(e)
		}
		f := filepath.Join(d, "Magterm-macos-arm64.zip")
		if e = os.WriteFile(f, []byte("fixture"), 0600); e != nil {
			t.Fatal(e)
		}
		for _, p := range []string{f, d} {
			if e = os.Chtimes(p, old, old); e != nil {
				t.Fatal(e)
			}
		}
	}
	m := NewUpdateManager(s, update.Config{CurrentVersion: "1.0.0"}, filepath.Join(t.TempDir(), "magterm"), false, false, func(string, string) error { return nil })
	admin, _ := s.AdminToken()
	tok, e := s.NewClient(engine.Admin, "fixture-client", "fixture")
	if e != nil {
		t.Fatal(e)
	}
	h := Server{Store: s, AdminToken: admin, Updater: m}.Handler()
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, method := range []string{"GET", "POST"} {
		path := "/api/v1/storage"
		if method == "POST" {
			path += "/prune-updates"
		}
		if w := call(method, path, tok, `{"apply":true}`); w.Code != 403 {
			t.Fatalf("scope leak: %d", w.Code)
		}
	}
	if w := call("POST", "/api/v1/storage/prune-updates", admin, `{}`); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if _, e = os.Stat(filepath.Join(s.Dir, "updates", "0.1.0")); e != nil {
		t.Fatal("default request was not dry run")
	}
	m.state = "downloading"
	if w := call("POST", "/api/v1/storage/prune-updates", admin, `{"apply":true}`); w.Code != 409 {
		t.Fatal("cleanup raced active updater", w.Body.String())
	}
	m.state = "idle"
	var wg sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- call("POST", "/api/v1/storage/prune-updates", admin, `{"apply":true}`)
		}()
	}
	wg.Wait()
	close(results)
	removed := 0
	for w := range results {
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		var rep update.StorageReport
		if e = json.Unmarshal(w.Body.Bytes(), &rep); e != nil {
			t.Fatal(e)
		}
		removed += len(rep.Removed)
	}
	if removed != 1 {
		t.Fatalf("concurrent removal count %d", removed)
	}
	var jobs, keys int
	if e = s.DB.QueryRow("SELECT (SELECT count(*) FROM jobs),(SELECT count(*) FROM idempotency_keys)").Scan(&jobs, &keys); e != nil || jobs != 1001 || keys != 1001 {
		t.Fatalf("task facts altered: %d %d %v", jobs, keys, e)
	}
	again, reused, e := s.StartWithIdempotency(engine.Admin, spec)
	if e != nil || !reused || again.ID != live.ID {
		t.Fatalf("idempotency broken: %+v %v %v", again, reused, e)
	}
	_, sl, e := s.WaitOutput(context.Background(), engine.Admin, live.ID, 0, 1000, 65536, "all")
	if e != nil || !strings.Contains(string(sl.Merged), "early") {
		t.Fatalf("active log lost: %q %v", sl.Merged, e)
	}
	t.Log("1000 historical records + live task and 1001 request bindings preserved; two cleanup calls remove exactly one obsolete cache")
}

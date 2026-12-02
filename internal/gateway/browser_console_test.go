package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestBrowserConsoleLifecycle(t *testing.T) {
	store, err := engine.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	token, err := store.AdminToken()
	if err != nil {
		t.Fatal(err)
	}
	web := NewBrowserConsole("127.0.0.1:0")
	h := Server{Store: store, AdminToken: token, Browser: web}.Handler()
	web.Bind(h)
	defer web.SetEnabled(false)
	main := httptest.NewServer(h)
	defer main.Close()
	client := &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request := func(method, url, ua, key, body string) (int, []byte) {
		t.Helper()
		r, e := http.NewRequest(method, url, bytes.NewBufferString(body))
		if e != nil {
			t.Fatal(e)
		}
		if ua != "" {
			r.Header.Set("User-Agent", ua)
		}
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		resp, e := client.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		data, e := io.ReadAll(resp.Body)
		if e != nil {
			t.Fatal(e)
		}
		return resp.StatusCode, data
	}
	check := func(method, url, ua, key, body string, want int) []byte {
		t.Helper()
		got, data := request(method, url, ua, key, body)
		if got != want {
			t.Fatalf("%s %s got %d want %d: %s", method, url, got, want, data)
		}
		return data
	}
	check("GET", main.URL+"/", "", "", "", 503)
	check("GET", main.URL+"/", "MagtermDesktop/1", "", "", 200)
	check("GET", main.URL+"/healthz", "", "", "", 200)
	check("PUT", main.URL+"/api/v1/web-console", "", "", `{"enabled":true}`, 401)
	ws, err := store.AddWorkspace(engine.Admin, engine.Workspace{Name: "ws", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_ = ws
	var status BrowserConsoleStatus
	data := check("PUT", main.URL+"/api/v1/web-console", "", token, `{"enabled":true}`, 200)
	if err = json.Unmarshal(data, &status); err != nil || !status.Enabled || status.URL == "" {
		t.Fatalf("bad status: %s", data)
	}
	check("GET", main.URL+"/", "", "", "", 307)
	check("GET", status.URL+"/", "", "", "", 200)
	check("GET", status.URL+"/app.js", "", "", "", 200)
	check("GET", status.URL+"/modules/api.js", "", "", "", 200)
	check("GET", main.URL+"/modules/api.js", "", "", "", 503)
	check("GET", main.URL+"/modules/api.js", "MagtermDesktop/1", "", "", 200)
	check("POST", status.URL+"/mcp", "", token, "{}", 404)
	check("GET", status.URL+"/api/v1/jobs", "", token, "", 200)
	check("PUT", status.URL+"/api/v1/web-console", "", token, `{"enabled":false}`, 200)
	if web.Status().Enabled {
		t.Fatal("still enabled")
	}
	if resp, e := client.Get(status.URL + "/healthz"); e == nil {
		resp.Body.Close()
		t.Fatal("browser listener still accepts connections")
	}
	check("GET", main.URL+"/", "MagtermDesktop/1", "", "", 200)
	check("GET", main.URL+"/healthz", "", "", "", 200)
	check("POST", main.URL+"/api/v1/tools/exec", "", token, `{"workspace":"ws","command":"printf gateway-alive","wait_ms":1000}`, 200)
	check("PUT", main.URL+"/api/v1/web-console", "", token, `{"enabled":true}`, 200)
	if !web.Status().Enabled {
		t.Fatal("cannot reopen")
	}
}

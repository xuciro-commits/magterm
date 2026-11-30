package update

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestReleaseHistoryRangeAndPagination(t *testing.T) {
	mk := func(tag, body string) map[string]any { return map[string]any{"tag_name": tag, "body": body} }
	first := []map[string]any{mk("v0.8.10", "目标版"), mk("v0.8.4", "旧版"), mk("v0.8.9", "中间版"), mk("v0.9.0", "范围外"), mk("v0.8.10", "duplicate"), {"tag_name": "v0.8.11", "draft": true}, {"tag_name": "v0.8.10-rc.1", "prerelease": true}}
	for len(first) < 100 {
		first = append(first, mk("bad"+strconv.Itoa(len(first)), "ignored"))
	}
	second := []map[string]any{mk("v0.8.8", "跨页版"), mk("v0.8.7", "")}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("page") == "1" {
			_ = json.NewEncoder(w).Encode(first)
		} else {
			_ = json.NewEncoder(w).Encode(second)
		}
	}))
	defer srv.Close()
	cfg := Config{APIBase: srv.URL}
	h, e := History(context.Background(), cfg, "0.8.4", "0.8.10", 1000)
	if e != nil || !h.Complete || len(h.Releases) != 4 || calls != 2 {
		t.Fatal(h, e, calls)
	}
	for i, v := range []string{"0.8.10", "0.8.9", "0.8.8", "0.8.7"} {
		if h.Releases[i].Version != v {
			t.Fatal(h)
		}
	}
	if h.Releases[3].Notes != "" {
		t.Fatal("fabricated notes")
	}
	h, e = History(context.Background(), cfg, "", "", 2)
	if e != nil || !h.Complete || len(h.Releases) != 2 || h.Releases[0].Version != "0.9.0" {
		t.Fatal(h, e)
	}
	h, e = History(context.Background(), cfg, "0.8.4", "0.8.12", 1000)
	if e != nil || h.Complete || h.Message == "" {
		t.Fatal("missing target hidden", h, e)
	}
}
func TestReleaseHistoryNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(429) }))
	defer srv.Close()
	h, e := History(context.Background(), Config{APIBase: srv.URL}, "0.8.4", "0.8.10", 1000)
	if e == nil || h.Complete {
		t.Fatal(h, e)
	}
}

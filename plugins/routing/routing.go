// Package routing provides the optional, read-only routing observation page.
// The execution core records traces regardless of whether this UI is linked.
package routing

import (
	"embed"
	"encoding/json"
	"io/fs"
	"magterm/internal/engine"
	"magterm/internal/pluginrt"
	"net/http"
)

//go:embed web/*
var assets embed.FS

func init() {
	web, err := fs.Sub(assets, "web")
	if err != nil {
		panic(err)
	}
	pluginrt.Register(pluginrt.Manifest{ID: "routing", API: 1, Name: "路由", Description: "智能体 → 网关 → 执行终端的真实请求", Page: "routing", CSS: "routing.css", Script: "client.js", Assets: web, Mount: mount})
}
func mount(mux *http.ServeMux, store *engine.Store, admin func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /api/v1/plugins/routing/activity", admin(func(w http.ResponseWriter, r *http.Request) { activity(store, w, r) }))
	mux.HandleFunc("GET /api/v1/plugins/routing/calls/{id}", admin(func(w http.ResponseWriter, r *http.Request) { callDetail(store, w, r) }))
	mux.HandleFunc("GET /api/v1/plugins/routing/job-calls/{id}", admin(func(w http.ResponseWriter, r *http.Request) { jobCalls(store, w, r) }))
	mux.HandleFunc("GET /api/v1/plugins/routing/output/{id}", admin(func(w http.ResponseWriter, r *http.Request) { jobOutput(store, w, r) }))
	mux.HandleFunc("GET /api/v1/plugins/routing/trace", admin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(store.Routes.Snapshot())
	}))
}

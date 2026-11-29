// Package pluginrt registers trusted, statically linked built-in plugins.
// It has no dependency on any individual plugin.
package pluginrt

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"sort"
	"sync"

	"magterm/internal/engine"
)

type Manifest struct {
	ID          string                                                                       `json:"id"`
	API         int                                                                          `json:"api"`
	Name        string                                                                       `json:"name"`
	Description string                                                                       `json:"description"`
	Page        string                                                                       `json:"page"`
	CSS         string                                                                       `json:"css"`
	Script      string                                                                       `json:"script"`
	Assets      fs.FS                                                                        `json:"-"`
	Mount       func(*http.ServeMux, *engine.Store, func(http.HandlerFunc) http.HandlerFunc) `json:"-"`
}

var mu sync.RWMutex
var entries = map[string]Manifest{}

type asciiMatcher func(string) bool

func (m asciiMatcher) MatchString(s string) bool { return m(s) }

var idPattern = asciiMatcher(func(s string) bool {
	if len(s) == 0 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
})

func Register(m Manifest) {
	mu.Lock()
	defer mu.Unlock()
	if m.API != 1 || !idPattern.MatchString(m.ID) || !idPattern.MatchString(m.Page) || m.Assets == nil || m.Mount == nil {
		panic("invalid built-in plugin: " + m.ID)
	}
	if _, ok := entries[m.ID]; ok {
		panic("duplicate plugin: " + m.ID)
	}
	for _, x := range entries {
		if x.Page == m.Page {
			panic("duplicate plugin page: " + m.Page)
		}
	}
	entries[m.ID] = m
}
func Registered() []Manifest {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]Manifest, 0, len(entries))
	for _, m := range entries {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
func Mount(mux *http.ServeMux, store *engine.Store, admin func(http.HandlerFunc) http.HandlerFunc) {
	manifests := Registered()
	mux.HandleFunc("GET /api/v1/plugins", admin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(manifests)
	}))
	for _, m := range manifests {
		prefix := "/plugins/" + m.ID + "/"
		mux.Handle("GET "+prefix, http.StripPrefix(prefix, http.FileServer(http.FS(m.Assets))))
		m.Mount(mux, store, admin)
	}
}

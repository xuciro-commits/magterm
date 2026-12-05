package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

// Warm full gateway dispatch, with authorized live server metadata and
// representative cached downstream tools. No process launch is included;
// cold discovery and physical transports have separate tests.
func BenchmarkCatalogWarmFull(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			s, e := engine.Open(b.TempDir())
			if e != nil {
				b.Fatal(e)
			}
			defer s.Close()
			if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "bench", Root: b.TempDir()}); e != nil {
				b.Fatal(e)
			}
			if _, e = s.NewClient(engine.Admin, "bench", "bench"); e != nil {
				b.Fatal(e)
			}
			p := engine.Principal{Name: "bench", Workspace: "bench"}
			count := min(n, 2000)
			for offset := 0; offset < n; offset += count {
				srv, e := s.AddMCPServer(engine.Admin, engine.MCPServer{Name: fmt.Sprintf("fixture-%d", offset), Command: "true"})
				if e != nil {
					b.Fatal(e)
				}
				if e = s.SetCapabilityBinding(engine.Admin, srv.ID, "local", true); e != nil {
					b.Fatal(e)
				}
				if e = s.SetCapabilityGrant(engine.Admin, p.Name, srv.ID, "local", true); e != nil {
					b.Fatal(e)
				}
				live, e := mcpServerAccess(s, p, srv.ID)
				if e != nil {
					b.Fatal(e)
				}
				server := catalogItem{ID: catalogID("mcp", srv.ID), Title: srv.Name, Node: "local", Revision: live.Revision}
				tools := make([]catalogItem, 0, min(count, n-offset))
				for i := offset; i < min(n, offset+count); i++ {
					tools = append(tools, catalogToolItem(server, srv.ID, fmt.Sprintf("fixture_tool_%06d", i), "fixture searchable operation 文件编辑 中文检索", json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`)))
				}
				s.CapabilityRuntime.RememberCatalog(catalogCacheKey(p, server), tools, true)
			}
			d := Local(s, p)
			for _, q := range []struct{ name, text string }{{"exact", fmt.Sprintf("fixture_tool_%06d", n-1)}, {"fuzzy", "searchable operation"}, {"cjk", "文件编辑"}, {"rare", "absent_string"}} {
				b.Run(q.name, func(b *testing.B) {
					raw, _ := json.Marshal(NodesArgs{Action: "search", Kind: "tool", Query: q.text, Limit: 5})
					r, e := d(context.Background(), "nodes", raw)
					if e != nil || r.IsError {
						b.Fatal(e, r.Text)
					}
					// Verify complete warm coverage; the timed loop must not accidentally
					// benchmark an empty/unauthorized catalog.
					var page catalogPage
					for _, line := range strings.Split(r.Text, "\n") {
						if strings.HasPrefix(line, "{") {
							_ = json.Unmarshal([]byte(line), &page)
						}
					}
					if page.Counts["tool"] != n || page.Coverage != "complete" {
						b.Fatal(page.Counts, page.Coverage)
					}
					b.ReportAllocs()
					times := make([]int64, b.N)
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						start := time.Now()
						if _, e = d(context.Background(), "nodes", raw); e != nil {
							b.Fatal(e)
						}
						times[i] = time.Since(start).Nanoseconds()
					}
					b.StopTimer()
					sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
					b.ReportMetric(float64(times[max(0, (95*len(times)+99)/100-1)]), "p95-ns")

				})
			}
		})
	}
}

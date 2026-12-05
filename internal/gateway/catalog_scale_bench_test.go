package gateway

import (
	"encoding/json"
	"fmt"
	"testing"
)

func BenchmarkCatalogPageScale(b *testing.B) {
	for _, n := range []int{100, 1000, 10000} {
		items := make([]catalogItem, n)
		for i := range items {
			items[i] = catalogItem{Kind: "tool", ID: fmt.Sprintf("tool:fixture:%06d", i), Title: fmt.Sprintf("fixture_tool_%06d", i), Summary: "fixture tool metadata with searchable description", Call: "exec(capability=fixture,operation=tool,arguments={...})", Schema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`)}
		}
		r := catalogRequest{Query: "fixture", Kind: "tool"}
		counts := map[string]int{"tool": n}
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				p, e := catalogPaginate(r, items, counts, "complete", 0)
				if e != nil || len(p.Items) != 5 {
					b.Fatal(p, e)
				}
			}
		})
	}
}

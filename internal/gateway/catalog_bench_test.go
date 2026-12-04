package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"magterm/internal/engine"
)

func BenchmarkCatalogDiscovery(b *testing.B) {
	s, e := engine.Open(b.TempDir())
	if e != nil {
		b.Fatal(e)
	}
	defer s.Close()
	_, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "bench", Root: b.TempDir()})
	if e != nil {
		b.Fatal(e)
	}
	if _, e = s.NewClient(engine.Admin, "bench", "bench"); e != nil {
		b.Fatal(e)
	}
	p := engine.Principal{Name: "bench", Workspace: "bench"}
	for i := 0; i < 80; i++ {
		name := fmt.Sprintf("bench-skill-%03d", i)
		id, e := s.ImportSkill(engine.Admin, engine.SkillImport{Folder: name, Files: map[string][]byte{"SKILL.md": []byte("---\nname: " + name + "\ndescription: fixture indexed skill\n---\nbody\n")}})
		if e != nil {
			b.Fatal(e)
		}
		if e = s.SetSkillEnabled(engine.Admin, id, true); e != nil {
			b.Fatal(e)
		}
		if e = s.SetSkillGrant(engine.Admin, id, p.Name, true); e != nil {
			b.Fatal(e)
		}
	}
	for _, r := range []struct {
		name string
		req  catalogRequest
	}{
		{"exact", catalogRequest{Action: "search", Query: "memo.add"}},
		{"help", catalogRequest{Action: "search", Query: "回复消息", Kind: "help"}},
		{"inspect", catalogRequest{Action: "inspect", ID: "memo.add"}},
		{"broad", catalogRequest{Action: "search", Query: "fixture indexed skill"}},
	} {
		b.Run(r.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, e := catalogDispatch(context.Background(), s, p, r.req); e != nil {
					b.Fatal(e)
				}
			}
		})
	}
	d := Local(s, p)
	for _, tc := range []struct{ name, query string }{{"gateway-exact", "memo.add"}, {"gateway-help", "回复消息"}, {"gateway-broad", "fixture indexed skill"}} {
		raw, _ := json.Marshal(NodesArgs{Action: "search", Query: tc.query})
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			ctx := context.Background()
			for i := 0; i < b.N; i++ {
				if _, err := d(ctx, "nodes", raw); err != nil {
					b.Fatal(err)
				}
			}
		})
	}

}

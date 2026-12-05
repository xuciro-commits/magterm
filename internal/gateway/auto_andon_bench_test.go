package gateway

import (
	"encoding/json"
	"testing"

	"magterm/internal/engine"
)

func BenchmarkGatewayHotPathAutoAndon(b *testing.B) {
	dir := b.TempDir()
	s, err := engine.Open(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	ws := b.TempDir()
	if _, err := s.AddWorkspace(engine.Admin, engine.Workspace{Name: "main", Root: ws}); err != nil {
		b.Fatal(err)
	}
	tok, err := s.NewClientWithGrants(engine.Admin, "benchclient", "main", engine.DefaultClientGrants())
	if err != nil {
		b.Fatal(err)
	}
	p, err := s.Auth(tok, "")
	if err != nil {
		b.Fatal(err)
	}
	d := Local(s, p)
	ctx := v2Context("bench-session")
	if _, err := d(ctx, "exec", json.RawMessage(`{"capability":"collab","operation":"checkin","arguments":{"role":"bench"}}`)); err != nil {
		b.Fatal(err)
	}
	payload := json.RawMessage(`{"action":"search","query":"wake","kind":"help"}`)

	b.Run("WithoutHook", func(b *testing.B) {
		s.Routes.SetFinishHook(nil)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := d(ctx, "nodes", payload); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("WithAutoAndonHook", func(b *testing.B) {
		s.Routes.SetFinishHook(s.Andon.Observe)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := d(ctx, "nodes", payload); err != nil {
				b.Fatal(err)
			}
		}
	})
}

package capability

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCatalogIndexMatchesScanAndOwnsSchema(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	words := []string{"abc", "a", "ab", "文件", "编辑", "表格", "Excel", "中文检索", "a-b", "🪛", "é"}
	items := make([]CatalogItem, 500)
	for i := range items {
		items[i] = CatalogItem{Kind: "tool", ID: fmt.Sprintf("tool:x:%04d", i), Title: words[rng.Intn(len(words))], Summary: words[rng.Intn(len(words))] + " " + words[rng.Intn(len(words))], Terms: words[rng.Intn(len(words))], Schema: []byte(`{"type":"object"}`)}
	}
	index := NewCatalogIndex(items)
	for _, q := range []string{"", "a", "ab", "abc", "文件", "文件编辑", "表格", "excel", "a-b", "🪛", "é", "absent", "中文检索"} {
		terms := strings.Fields(q)
		want := map[string]int{}
		for i := range items {
			if n := items[i].Score(q, terms); n > 0 {
				want[items[i].ID] = n
			}
		}
		got := map[string]int{}
		for _, m := range index.Match(q, terms, nil) {
			if _, ok := got[m.Item.ID]; ok {
				t.Fatal("duplicate", m.Item.ID)
			}
			got[m.Item.ID] = m.Score
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("query %q: got %d want %d", q, len(got), len(want))
		}
	}
	items[0].Schema[0] = 'X'
	matches := index.Exact("tool:x:0000", nil)
	if len(matches) != 1 || string(matches[0].Item.Schema) != `{"type":"object"}` {
		t.Fatal(matches)
	}
}
func TestCatalogProbeReservationBoundAndRevocation(t *testing.T) {
	var r Runtime
	keys := []Identity{{Actor: "a", Resource: "1"}, {Actor: "a", Resource: "2"}, {Actor: "a", Resource: "3"}, {Actor: "a", Resource: "4"}, {Actor: "a", Resource: "5"}}
	var finishes []func([]CatalogItem, bool)
	for i := 0; i < 4; i++ {
		f, ok := r.ReserveCatalogProbe(keys[i])
		if !ok {
			t.Fatal(i)
		}
		finishes = append(finishes, f)
	}
	if _, ok := r.ReserveCatalogProbe(keys[0]); ok {
		t.Fatal("duplicate probe")
	}
	if _, ok := r.ReserveCatalogProbe(keys[4]); ok {
		t.Fatal("global fanout exceeded")
	}
	r.Invalidate("a", "1")
	finishes[0]([]CatalogItem{{ID: "revoked"}}, true)
	finishes[0]([]CatalogItem{{ID: "duplicate"}}, true)
	if _, _, ok := r.Catalog(keys[0]); ok {
		t.Fatal("revoked probe resurrected")
	}
	f, ok := r.ReserveCatalogProbe(keys[4])
	if !ok {
		t.Fatal("slot not released")
	}
	f([]CatalogItem{{ID: "valid"}}, true)
	for _, finish := range finishes[1:] {
		finish([]CatalogItem{}, false)
	}
	if r.catalogProbes != 0 {
		t.Fatal(r.catalogProbes)
	}
	// TTL expiry drops projection but preserves scheduling history.
	key := keys[1]
	r.mu.Lock()
	e := r.catalog[key]
	e.expires = time.Now().Add(-time.Second)
	r.catalog[key] = e
	r.mu.Unlock()
	before := r.CatalogLastAttempt(key)
	if _, _, ok := r.Catalog(key); ok || before.IsZero() || r.CatalogLastAttempt(key) != before {
		t.Fatal("TTL lost attempt history")
	}
	r.Close()
	if _, ok := r.ReserveCatalogProbe(keys[0]); ok {
		t.Fatal("closed runtime accepted work")
	}
}

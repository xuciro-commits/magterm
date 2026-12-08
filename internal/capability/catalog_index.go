package capability

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"hash"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CatalogItem is the immutable discovery projection for one visible item.
// Its normalized search fields and fingerprint are derived from this same
// projection when cached. They are never serialized to the caller.
type CatalogItem struct {
	Kind                                    string          `json:"kind"`
	ID                                      string          `json:"id"`
	Title                                   string          `json:"title"`
	Summary                                 string          `json:"summary,omitempty"`
	Node                                    string          `json:"node,omitempty"`
	Layer                                   string          `json:"layer,omitempty"`
	State                                   string          `json:"state,omitempty"`
	Call                                    string          `json:"call,omitempty"`
	Schema                                  json.RawMessage `json:"input_schema,omitempty"`
	Terms                                   string          `json:"-"`
	Revision                                int64           `json:"-"`
	titleLower, idLower, headline, haystack string
	fingerprint                             [32]byte
	prepared                                bool
}

func (v *CatalogItem) prepare(w *CatalogHashWriter) {
	v.titleLower, v.idLower = strings.ToLower(v.Title), strings.ToLower(v.ID)
	v.headline = v.titleLower + " " + v.idLower
	v.haystack = v.headline + " " + strings.ToLower(v.Summary+" "+v.Terms)
	w.h.Reset()
	w.rawItem(v)
	v.fingerprint = w.Sum()
	v.prepared = true
}

// CatalogHashWriter amortizes the scratch buffer over a page and avoids
// serializing entire documents on the request path.
type CatalogHashWriter struct {
	h       hash.Hash
	num     [8]byte
	scratch [4096]byte
}

func NewCatalogHashWriter() *CatalogHashWriter { return &CatalogHashWriter{h: sha256.New()} }
func (w *CatalogHashWriter) Int(n int64) {
	binary.LittleEndian.PutUint64(w.num[:], uint64(n))
	w.h.Write(w.num[:])
}
func (w *CatalogHashWriter) String(s string) {
	w.Int(int64(len(s)))
	for len(s) > 0 {
		n := copy(w.scratch[:], s)
		w.h.Write(w.scratch[:n])
		s = s[n:]
	}
}
func (w *CatalogHashWriter) bytes(b []byte) { w.Int(int64(len(b))); w.h.Write(b) }
func (w *CatalogHashWriter) Item(v *CatalogItem) {
	if v.prepared {
		w.Int(1)
		w.h.Write(v.fingerprint[:])
		return
	}
	w.Int(0)
	w.rawItem(v)
}
func (w *CatalogHashWriter) rawItem(v *CatalogItem) {
	w.String(v.Kind)
	w.String(v.ID)
	w.String(v.Title)
	w.String(v.Summary)
	w.String(v.Node)
	w.String(v.State)
	w.String(v.Layer)
	w.String(v.Call)
	w.String(v.Terms)
	w.Int(v.Revision)
	w.bytes(v.Schema)
}
func (w *CatalogHashWriter) Sum() [32]byte { var out [32]byte; w.h.Sum(out[:0]); return out }

// PrepareCatalogItem derives immutable fields for static, trusted help.
func PrepareCatalogItem(v CatalogItem) CatalogItem {
	v.prepare(NewCatalogHashWriter())
	return v
}

func (v *CatalogItem) Exact(q string) bool {
	if v.prepared {
		return q == v.titleLower || q == v.idLower
	}
	return q == strings.ToLower(v.Title) || q == strings.ToLower(v.ID)
}
func (v *CatalogItem) Score(q string, terms []string) int {
	if q == "" {
		return 1
	}
	if v.Exact(q) {
		return 1000
	}
	headline, all := v.headline, v.haystack
	if !v.prepared {
		headline = strings.ToLower(v.Title) + " " + strings.ToLower(v.ID)
		all = headline + " " + strings.ToLower(v.Summary+" "+v.Terms)
	}
	score := 0
	if strings.Contains(headline, q) {
		score += 100
	} else if strings.Contains(all, q) {
		score += 60
	}
	for _, x := range terms {
		if strings.Contains(headline, x) {
			score += 12
		} else if strings.Contains(all, x) {
			score += 4
		}
	}
	// Canonical operation help declares its own action/object vocabulary.
	// Prefer the longest matching complete semantic phrase over a pile of
	// overlapping Chinese bigrams. This separates read-output, send-input,
	// execution and status without a list of query-specific exceptions.
	// Limit this to the small trusted help projection; downstream tool and
	// skill descriptions retain the existing indexed ranking.
	if score > 0 && v.Kind == "help" {
		best := 0
		for _, phrase := range strings.Fields(strings.ToLower(v.Terms)) {
			n := utf8.RuneCountInString(phrase)
			if n < 3 || !strings.ContainsFunc(phrase, func(r rune) bool { return unicode.Is(unicode.Han, r) }) || !strings.Contains(q, phrase) {
				continue
			}
			if n > 6 {
				n = 6
			}
			if weight := 12 + n*10; weight > best {
				best = weight
			}
		}
		score += best
	}
	return score
}

type CatalogMatch struct {
	Item  *CatalogItem
	Score int
}

// CatalogIndex belongs to exactly one actor/resource/node/revision cache
// entry. Cache invalidation drops documents, exact map and postings together.
type CatalogIndex struct {
	items       []CatalogItem
	exact       map[string][]uint16
	grams       map[uint32][]uint16
	bytes       int
	fingerprint [32]byte
}

func catalogGram(s string, i int) uint32 {
	return uint32(s[i])<<16 | uint32(s[i+1])<<8 | uint32(s[i+2])
}

func NewCatalogIndex(items []CatalogItem) *CatalogIndex {
	// Discovery already bounds each downstream server to 2048 items.
	// Keep the index self-contained and do not retain mutable caller slices.
	if len(items) > 2048 {
		return nil
	}
	x := &CatalogIndex{items: slices.Clone(items), exact: make(map[string][]uint16), grams: make(map[uint32][]uint16)}
	// Derived postings have their own per-source share within the existing
	// cache budget. If they exceed it, keep normalized documents and fall
	// back to a full scan; never silently omit tools.
	const postingBudget = 2 << 20
	postingBytes := 0

	slices.SortFunc(x.items, func(a, b CatalogItem) int { return strings.Compare(a.ID, b.ID) })
	w := NewCatalogHashWriter()
	for i := range x.items {
		v := &x.items[i]
		v.Schema = slices.Clone(v.Schema)
		v.prepare(w)
		// Account for owned projection strings, struct, map entries and backing
		// slices conservatively; the limit is an estimate, not an RSS claim.
		x.bytes += 320 + len(v.Kind) + len(v.ID) + len(v.Title) + len(v.Summary) + len(v.Node) + len(v.State) + len(v.Layer) + len(v.Call) + len(v.Schema) + len(v.Terms) + len(v.titleLower) + len(v.idLower) + len(v.headline) + len(v.haystack)
		x.exact[v.titleLower] = append(x.exact[v.titleLower], uint16(i))
		if v.idLower != v.titleLower {
			x.exact[v.idLower] = append(x.exact[v.idLower], uint16(i))
		}
		// Every posting contains each document once. A byte trigram is also
		// safe for UTF-8 substring matching, including CJK; scoring verifies
		// the full text, so collisions/candidate false positives are harmless.
		if x.grams != nil {
			for j := 0; j+3 <= len(v.haystack); j++ {
				g := catalogGram(v.haystack, j)
				p, ok := x.grams[g]
				if len(p) > 0 && p[len(p)-1] == uint16(i) {
					continue
				}
				oldCap := cap(p)
				p = append(p, uint16(i))
				if !ok {
					postingBytes += 48
				}
				postingBytes += 2 * (cap(p) - oldCap)
				if postingBytes > postingBudget {
					x.grams = nil
					postingBytes = 0
					break
				}
				x.grams[g] = p
			}
		}
	}
	for k, p := range x.exact {
		x.bytes += 64 + len(k) + 2*cap(p)
	}
	x.bytes += postingBytes
	w.h.Reset()
	w.Int(int64(len(x.items)))
	for i := range x.items {
		w.Item(&x.items[i])
	}
	x.fingerprint = w.Sum()
	return x
}
func (x *CatalogIndex) Len() int {
	if x == nil {
		return 0
	}
	return len(x.items)
}
func (x *CatalogIndex) Bytes() int {
	if x == nil {
		return 0
	}
	return x.bytes
}
func (x *CatalogIndex) Exact(q string, out []CatalogMatch) []CatalogMatch {
	for _, i := range x.exact[q] {
		out = append(out, CatalogMatch{&x.items[i], 1000})
	}
	return out
}
func (w *CatalogHashWriter) Index(x *CatalogIndex) { w.h.Write(x.fingerprint[:]) }

func (x *CatalogIndex) Match(q string, terms []string, out []CatalogMatch) []CatalogMatch {
	x.VisitMatches(q, terms, func(m CatalogMatch) { out = append(out, m) })
	return out
}

func (x *CatalogIndex) VisitMatches(q string, terms []string, visit func(CatalogMatch)) {
	// Ranking accepts a full phrase OR any term. Union the rarest necessary
	// posting of each alternative, then evaluate the original scoring rule.
	// Short terms and broad queries use a bounded linear scan instead.
	var sets [][]uint16
	scan := q == "" || x.grams == nil
	total := 0
	add := func(s string) {
		if len(s) < 3 {
			scan = true
			return
		}
		var best []uint16
		for i := 0; i+3 <= len(s); i++ {
			p := x.grams[catalogGram(s, i)]
			if len(p) == 0 {
				return
			}
			if i == 0 || len(p) < len(best) {
				best = p
			}
		}
		sets = append(sets, best)
		total += len(best)
	}
	if !scan {
		add(q)
		for _, t := range terms {
			add(t)
		}
	}
	score := func(i int) {
		v := &x.items[i]
		if n := v.Score(q, terms); n > 0 {
			visit(CatalogMatch{v, n})
		}
	}
	if scan || total >= len(x.items) {
		for i := range x.items {
			score(i)
		}
		return
	}
	if total == 0 {
		return
	}
	var seen [2048]bool
	for _, p := range sets {
		for _, i := range p {
			if !seen[i] {
				seen[i] = true
				score(int(i))
			}
		}
	}
	return
}

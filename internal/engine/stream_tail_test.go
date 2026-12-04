package engine

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func BenchmarkFramedTail(b *testing.B) {
	for _, tc := range []struct {
		name         string
		frames, size int
	}{{"dense", 200000, 16}, {"sparse", 512, 4096}} {
		b.Run(tc.name, func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "tail.iop")
			frame := make([]byte, 5+tc.size)
			frame[0] = StreamStdout
			binary.BigEndian.PutUint32(frame[1:5], uint32(tc.size))
			if err := os.WriteFile(path, bytes.Repeat(frame, tc.frames), 0600); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s, e := readFramedFile(path, -1, 1024, "all")
				if e != nil || len(s.Merged) == 0 || s.More {
					b.Fatal(s.NextCursor, e)
				}
			}
		})
	}
}

// The previous implementation selected the suffix by walking frame metadata
// backwards. Keep that algorithm as an independent test oracle, not a second
// production path.
func legacyTailOffset(frames []int, budget int) int64 {
	if budget <= 0 {
		budget = 65536
	}
	i, sum := len(frames)-1, 0
	for i > 0 && sum+frames[i] <= budget {
		sum += frames[i]
		i--
	}
	if sum+frames[i] > budget && i < len(frames)-1 {
		i++
	}
	var off int64
	for _, n := range frames[:i] {
		off += int64(5 + n)
	}
	return off
}
func TestFramedTailLegacyEquivalence(t *testing.T) {
	rng := rand.New(rand.NewSource(133))
	cases := [][]int{{0}, {0, 0, 0}, {16, 0, 0}, {0, 16, 0}, {0, 16, 0, 0, 2}, {16, 0, 0, 16}, {8, 8, 0, 8}, {256, 0, 1, 2, 0}, {0, 256, 0, 0}, {4091, 0, 4096, 4097, 0, 16}, {0, 0, 0, 0, 0}}
	for i := 0; i < 60; i++ {
		frames := make([]int, 1+rng.Intn(180))
		for j := range frames {
			if rng.Intn(4) != 0 {
				frames[j] = rng.Intn(70)
			}
		}
		cases = append(cases, frames)
	}
	path := filepath.Join(t.TempDir(), "tail.iop")
	for ci, frames := range cases {
		var raw []byte
		for i, n := range frames {
			h := []byte{byte(1 + i%3), 0, 0, 0, 0}
			binary.BigEndian.PutUint32(h[1:], uint32(n))
			raw = append(raw, h...)
			raw = append(raw, bytes.Repeat([]byte{byte(i)}, n)...)
		}
		for si, suffix := range [][]byte{nil, {1, 0}, {2, 0, 0, 0, 8, 9}, {9, 0, 0, 0, 0}} {
			if e := os.WriteFile(path, append(append([]byte(nil), raw...), suffix...), 0600); e != nil {
				t.Fatal(e)
			}
			for _, budget := range []int{1, 7, 16, 63, 1024, 65536} {
				f, e := os.Open(path)
				if e != nil {
					t.Fatal(e)
				}
				got, ok := tailFrameCursor(f, int64(len(raw)+len(suffix)), budget)
				f.Close()
				want := legacyTailOffset(frames, budget)
				if !ok || got != want {
					t.Fatalf("case %d suffix %d budget %d offset %d != %d", ci, si, budget, got, want)
				}
				for _, filter := range []string{"all", "stdout", "stderr"} {
					actual, ae := readFramedFile(path, -1, budget, filter)
					expected, ee := readFramedFile(path, want, budget, filter)
					if fmt.Sprint(ae) != fmt.Sprint(ee) || !reflect.DeepEqual(actual, expected) {
						t.Fatalf("case %d suffix %d budget %d filter %s differs", ci, si, budget, filter)
					}
				}
			}
		}
	}
}
func TestFramedTailManyEmptyFrames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.iop")
	raw := bytes.Repeat([]byte{1, 0, 0, 0, 0}, 200000)
	if e := os.WriteFile(path, raw, 0600); e != nil {
		t.Fatal(e)
	}
	s, e := readFramedFile(path, -1, 1, "all")
	if e != nil || s.Cursor != 0 || s.NextCursor != int64(len(raw)) || s.More || len(s.Merged) != 0 {
		t.Fatalf("unexpected empty tail: %+v %v", s, e)
	}
}

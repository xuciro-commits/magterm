package engine

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func streamFixture(tb testing.TB) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "fixture.iop")
	f, e := os.Create(path)
	if e != nil {
		tb.Fatal(e)
	}
	w := newFramedWriter(f, nil)
	for i := 0; i < 512; i++ {
		stream := StreamStdout
		if i%2 == 1 {
			stream = StreamStderr
		}
		if _, e = w.WriteStream(stream, bytes.Repeat([]byte{byte(i)}, 4096)); e != nil {
			tb.Fatal(e)
		}
	}
	if e = f.Close(); e != nil {
		tb.Fatal(e)
	}
	return path
}
func TestFramedCursorFilteredAndPartialHeader(t *testing.T) {
	path := streamFixture(t)
	st, e := os.Stat(path)
	if e != nil {
		t.Fatal(e)
	}
	f, e := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = f.Write([]byte{1, 0}); e != nil {
		t.Fatal(e)
	}
	f.Close()
	for _, filter := range []string{"all", "stdout", "stderr"} {
		var cursor int64
		var stdout, stderr []byte
		for {
			sl, e := readFramedFile(path, cursor, 32768, filter)
			if e != nil {
				t.Fatal(e)
			}
			stdout = append(stdout, sl.Stdout...)
			stderr = append(stderr, sl.Stderr...)
			if sl.NextCursor <= cursor {
				t.Fatal("cursor stalled")
			}
			cursor = sl.NextCursor
			if !sl.More {
				break
			}
		}
		if cursor != st.Size() {
			t.Fatalf("cursor=%d want committed=%d", cursor, st.Size())
		}
		var a, b []byte
		for i := 0; i < 512; i++ {
			if i%2 == 0 && filter != "stderr" {
				a = append(a, bytes.Repeat([]byte{byte(i)}, 4096)...)
			}
			if i%2 == 1 && filter != "stdout" {
				b = append(b, bytes.Repeat([]byte{byte(i)}, 4096)...)
			}
		}
		if !bytes.Equal(a, stdout) || !bytes.Equal(b, stderr) {
			t.Fatal("filtered byte mismatch", filter)
		}
	}
}
func BenchmarkFramedRead(b *testing.B) {
	path := streamFixture(b)
	for _, filter := range []string{"all", "stdout"} {
		b.Run(filter, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(2 << 20)
			for i := 0; i < b.N; i++ {
				sl, e := readFramedFile(path, 0, 2<<20, filter)
				if e != nil || sl.More {
					b.Fatal(e)
				}
			}
		})
	}
}

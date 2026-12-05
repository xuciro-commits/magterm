package engine

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
)

func TestFramedLogHardCapAndPagedRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cap.iop")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := newFramedWriter(f, nil)
	payload := bytes.Repeat([]byte{0xff, 0, 0x80, 0x41}, 65536)
	expected := sha256.New()
	var count int64
	for i := 0; w.Size() < MaxLogBytes; i++ {
		stream := StreamStdout
		if i%2 == 1 {
			stream = StreamStderr
		}
		keep := min(int64(len(payload)), MaxLogBytes-w.Size()-frameHeaderLen)
		if keep <= 0 {
			t.Fatal("fixture cannot reach exact cap")
		}
		n, e := w.WriteStream(stream, payload)
		if e != nil || n != len(payload) {
			t.Fatalf("write n=%d err=%v", n, e)
		}
		expected.Write(payload[:keep])
		count += keep
	}
	for _, s := range []byte{StreamStdout, StreamStderr, StreamPTY} {
		n, e := w.WriteStream(s, payload)
		if e != nil || n != len(payload) {
			t.Fatalf("post-cap writer n=%d err=%v", n, e)
		}
	}
	if !w.Truncated() || w.Size() != MaxLogBytes {
		t.Fatalf("size=%d truncated=%v", w.Size(), w.Truncated())
	}
	if e := f.Close(); e != nil {
		t.Fatal(e)
	}
	st, e := os.Stat(path)
	if e != nil || st.Size() != MaxLogBytes {
		t.Fatalf("disk stat=%v err=%v", st, e)
	}
	actual := sha256.New()
	var cursor, got int64
	for {
		page, e := readFramedFile(path, cursor, 1<<20, "all")
		if e != nil {
			t.Fatal(e)
		}
		if page.NextCursor <= cursor || len(page.Merged) > 1<<20 || len(page.Merged) != len(page.Stdout)+len(page.Stderr) {
			t.Fatal("invalid bounded page")
		}
		actual.Write(page.Merged)
		got += int64(len(page.Merged))
		cursor = page.NextCursor
		if !page.More {
			break
		}
	}
	if cursor != MaxLogBytes || count != got || !bytes.Equal(expected.Sum(nil), actual.Sum(nil)) {
		t.Fatalf("cursor=%d payload=%d/%d", cursor, got, count)
	}
}

package engine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVisibleRecordsAreSeparateFromPTY(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.iop")
	f, e := os.Create(path)
	if e != nil {
		t.Fatal(e)
	}
	w := newFramedWriter(f, nil)
	_, _ = w.WriteStream(StreamPTY, []byte("raw shell output"))
	_, _ = w.WriteStream(StreamInteraction, []byte("{\"state\":\"answered\",\"text\":\"中文\"}\n"))
	_, _ = w.WriteStream(StreamPTY, []byte("more shell"))
	_, _ = w.WriteStream(StreamInteraction, []byte("{\"state\":\"canceled\"}\n"))
	_ = f.Close()
	normal, e := readFramedFile(path, 0, 65536, "all")
	if e != nil || string(normal.Merged) != "raw shell outputmore shell" {
		t.Fatal(string(normal.Merged), e)
	}
	out, e := visibleLogRead(path, 0, true, false)
	if e != nil || len(out.Events) != 2 || out.Events[0].Text != "中文" || out.Active || out.NextCursor != normal.NextCursor {
		t.Fatal(out, e)
	}
}

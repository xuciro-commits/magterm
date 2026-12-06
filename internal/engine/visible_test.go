package engine

import (
	"encoding/json"
	"magterm/internal/ptycore"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

type visibleReadFixture struct{ started chan int }

func (*visibleReadFixture) ReplyInteraction(string, ...ptycore.InteractionPolicy) (bool, error) {
	return true, nil
}
func (*visibleReadFixture) InteractionStarted() bool { return true }
func (f *visibleReadFixture) BeginInteractionRead(ms int) (func(bool), time.Duration) {
	f.started <- ms
	return func(bool) {}, 2 * time.Second
}

func TestVisibleControlExtensionDoesNotEndRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.iop")
	f, e := os.Create(path)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	broker := NewStreamBroker()
	fw := newFramedWriter(f, func() { broker.Publish("id") })
	view := &visibleReadFixture{started: make(chan int, 1)}
	mux := http.NewServeMux()
	registerVisibleControl(mux, view, path, broker, "id", fw)
	done := make(chan VisibleRead, 1)
	go func() {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/interaction/read", strings.NewReader(`{"cursor":0,"wait_ms":60000}`)))
		var out VisibleRead
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		done <- out
	}()
	select {
	case ms := <-view.started:
		if ms != 60000 {
			t.Fatal(ms)
		}
	case <-time.After(time.Second):
		t.Fatal("read not armed")
	}
	_, _ = fw.WriteStream(StreamInteraction, []byte("{\"state\":\"extended\",\"remaining_s\":10}\n"))
	select {
	case out := <-done:
		t.Fatalf("extension prematurely completed read: %+v", out)
	case <-time.After(50 * time.Millisecond):
	}
	_, _ = fw.WriteStream(StreamInteraction, []byte("{\"state\":\"answered\",\"text\":\"完整句子\"}\n"))
	select {
	case out := <-done:
		if len(out.Events) != 2 || out.Events[1].Text != "完整句子" {
			t.Fatal(out)
		}
	case <-time.After(time.Second):
		t.Fatal("no answer")
	}
}

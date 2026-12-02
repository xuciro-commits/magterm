package update

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoragePruneConservativeAndRepeatable(t *testing.T) {
	home := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	put := func(rel string, when time.Time) {
		t.Helper()
		path := filepath.Join(home, rel)
		if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(path, []byte("fixture"), 0600); e != nil {
			t.Fatal(e)
		}
		for p := path; p != home; p = filepath.Dir(p) {
			if e := os.Chtimes(p, when, when); e != nil {
				t.Fatal(e)
			}
		}
	}
	for _, v := range []string{"1.0.0", "1.0.1", "1.0.2", "1.0.3", "1.0.4", "1.0.5", "1.0.6", "1.0.7", "1.0.8", "2.0.0", "2.1.0"} {
		put("updates/"+v+"/Magterm-macos-arm64.zip", old)
	}
	put("updates/1.0.2/user-note.txt", old)
	put("updates/1.0.3/attempt-abandoned/magterm-linux-amd64.tar.gz.part", old)
	put("updates/1.0.4/Magterm-macos-arm64.zip", time.Now())
	for _, p := range []string{"logs/fixture.iop", "magterm.db", "backups/config", "run/active.stdin", "relay-artifacts/fixture", "admin.token"} {
		put(p, old)
	}
	outside := filepath.Join(t.TempDir(), "sentinel")
	if e := os.WriteFile(outside, []byte("do not delete"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(outside, filepath.Join(home, "updates/1.0.5/link")); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(filepath.Dir(outside), filepath.Join(home, "updates/0.1.0")); e != nil {
		t.Fatal(e)
	}
	r, e := InspectStorage(home, "2.0.0", "1.0.6", false, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	if r.ReclaimableBytes != 28 {
		t.Fatalf("dry-run candidates: %+v", r.Updates)
	}
	if _, e = os.Stat(filepath.Join(home, "updates/1.0.0")); e != nil {
		t.Fatal("dry-run mutated storage", e)
	}
	r, e = InspectStorage(home, "2.0.0", "1.0.6", true, time.Now())
	if e != nil {
		t.Fatal(e)
	}
	if len(r.Removed) != 3 || r.RemovedBytes != 28 {
		t.Fatalf("prune: %+v", r)
	}
	for _, v := range []string{"1.0.2", "1.0.4", "1.0.5", "1.0.6", "1.0.7", "1.0.8", "2.0.0", "2.1.0", "0.1.0"} {
		if _, e = os.Lstat(filepath.Join(home, "updates", v)); e != nil {
			t.Fatal("removed protected", v, e)
		}
	}
	if _, e = os.Stat(outside); e != nil {
		t.Fatal("outside cache removed", e)
	}
	for _, p := range []string{"logs/fixture.iop", "magterm.db", "backups/config", "run/active.stdin", "relay-artifacts/fixture", "admin.token"} {
		if b, e := os.ReadFile(filepath.Join(home, p)); e != nil || string(b) != "fixture" {
			t.Fatal("protected state modified", p, e)
		}
	}
	again, e := InspectStorage(home, "2.0.0", "1.0.6", true, time.Now())
	if e != nil || len(again.Removed) != 0 {
		t.Fatalf("repeat: %+v %v", again, e)
	}
	if CanPrune(home, filepath.Join(home, "updates", "2.0.0", "unpacked", "magterm")) {
		t.Fatal("installed target inside cache accepted")
	}
}

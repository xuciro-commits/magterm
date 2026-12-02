package gateway

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestInstalledSkillPackageLifecycle(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".agents", "skills")
	store, e := engine.Open(filepath.Join(t.TempDir(), "store"))
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	if _, e = store.AddWorkspace(engine.Admin, engine.Workspace{Name: "main", Root: home}); e != nil {
		t.Fatal(e)
	}
	if _, e = store.NewClientWithGrants(engine.Admin, "chat", "main", engine.ClientGrants{AllowedNodes: []string{"*"}}); e != nil {
		t.Fatal(e)
	}
	actor := engine.Principal{Name: "chat", Workspace: "main"}
	lock := map[string]skillLockEntry{}
	put := func(name, body, commit string) {
		t.Helper()
		d := filepath.Join(root, name)
		if e := os.MkdirAll(d, 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(filepath.Join(d, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: Example skill\n---\n"+body), 0600); e != nil {
			t.Fatal(e)
		}
		lock[name] = skillLockEntry{Source: "owner/package", SourceURL: "https://github.com/owner/package.git", Commit: commit}
		b, _ := json.Marshal(map[string]any{"skills": lock})
		if e := os.WriteFile(filepath.Join(home, ".agents", ".skill-lock.json"), b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	sync := func() WallSyncResult { var r WallSyncResult; SyncHostSkills(store, home, nil, &r); return r }
	views := func() map[string]engine.SkillView {
		t.Helper()
		vs, e := store.SkillViews(engine.Admin)
		if e != nil {
			t.Fatal(e)
		}
		out := map[string]engine.SkillView{}
		for _, v := range vs {
			out[v.Entry.Frontmatter["name"].(string)] = v
		}
		return out
	}
	put("entry", "Read ../helper/SKILL.md", "v1")
	put("helper", "before", "v1")
	// Backfill an old snapshot created before package provenance existed.
	md, _ := os.ReadFile(filepath.Join(root, "entry", "SKILL.md"))
	id, e := store.ImportSkill(engine.Admin, engine.SkillImport{Folder: "entry", Files: map[string][]byte{"SKILL.md": md}})
	if e != nil {
		t.Fatal(e)
	}
	if e = store.SetSkillEnabled(engine.Admin, id, true); e != nil {
		t.Fatal(e)
	}
	if e = store.SetSkillGrant(engine.Admin, id, "chat", true); e != nil {
		t.Fatal(e)
	}
	if r := sync(); len(r.ImportedSkills) != 1 {
		t.Fatalf("sync: %+v", r)
	}
	v := views()
	if v["entry"].ID != id || v["entry"].Source.Package != "owner/package" || v["helper"].Source.Commit != "v1" {
		t.Fatalf("provenance: %+v", v)
	}
	base, _ := url.Parse(v["entry"].Entry.URI)
	rel, _ := url.Parse("../helper/SKILL.md")
	alias := base.ResolveReference(rel).String()
	if f, e := store.ReadSkillFile(actor, alias); e != nil || !strings.Contains(string(f.Data), "before") {
		t.Fatalf("relative read: %s %v", f.Data, e)
	}
	if e = store.SetSkillGrant(engine.Admin, v["helper"].ID, "chat", false); e != nil {
		t.Fatal(e)
	}
	if _, e = store.ReadSkillFile(actor, alias); e == nil {
		t.Fatal("relative path bypassed grant")
	}
	if e = store.SetSkillPackageEnabled(engine.Admin, "owner/package", false); e != nil {
		t.Fatal(e)
	}
	put("helper", "after", "v2")
	put("extra", "new", "v2")
	r := sync()
	if len(r.UpdatedSkills) != 1 || len(r.ImportedSkills) != 1 {
		t.Fatalf("update: %+v", r)
	}
	n := views()
	if n["helper"].ID != v["helper"].ID || n["helper"].Revision <= v["helper"].Revision || n["helper"].Enabled || n["extra"].Enabled || len(n["helper"].Agents) != 0 || len(n["extra"].Agents) != 0 {
		t.Fatalf("state lost: %+v", n)
	}
	if r = sync(); len(r.UpdatedSkills)+len(r.ImportedSkills) != 0 {
		t.Fatalf("not idempotent: %+v", r)
	}
	if e = store.SetSkillPackageGrant(engine.Admin, "owner/package", "chat", true); e != nil {
		t.Fatal(e)
	}
	if e = store.SetSkillPackageEnabled(engine.Admin, "owner/package", true); e != nil {
		t.Fatal(e)
	}
	if f, e := store.ReadSkillFile(actor, alias); e != nil || !strings.Contains(string(f.Data), "after") {
		t.Fatalf("updated relative read: %s %v", f.Data, e)
	}
	if e = os.RemoveAll(filepath.Join(root, "helper")); e != nil {
		t.Fatal(e)
	}
	sync()
	if !views()["helper"].Source.Missing {
		t.Fatal("missing source not surfaced")
	}
	put("helper", "after", "v2")
	sync()
	if views()["helper"].Source.Missing {
		t.Fatal("restored source still missing")
	}
	if e = os.RemoveAll(filepath.Join(root, "helper")); e != nil {
		t.Fatal(e)
	}
	sync()
	removed, e := store.RemoveMissingSkillPackage(engine.Admin, "owner/package")
	if e != nil || removed != 1 {
		t.Fatalf("cleanup: %d %v", removed, e)
	}
	if _, ok := views()["helper"]; ok {
		t.Fatal("missing snapshot retained")
	}
	if _, ok := views()["entry"]; !ok {
		t.Fatal("live sibling deleted")
	}
	sync()
	if _, ok := views()["helper"]; ok {
		t.Fatal("removed snapshot recreated")
	}

}

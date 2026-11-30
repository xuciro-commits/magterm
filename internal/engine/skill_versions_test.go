package engine

import (
	"bytes"
	"errors"
	"testing"
)

func TestSkillVersionRollback(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.AddWorkspace(Admin, Workspace{Name: "test", Root: t.TempDir(), Shell: true}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.NewClient(Admin, "agent", "test"); e != nil {
		t.Fatal(e)
	}
	p := Principal{Name: "agent", Workspace: "test"}
	makeInput := func(b byte) SkillImport {
		return SkillImport{Folder: "demo", Files: map[string][]byte{"SKILL.md": []byte("---\nname: demo\ndescription: Demo\n---\nbody"), "binary file.dat": {b, 0, 255}, "empty": []byte{}}}
	}
	id, e := s.ImportSkill(Admin, makeInput(1))
	if e != nil {
		t.Fatal(e)
	}
	view := func() SkillView {
		xs, e := s.SkillViews(Admin)
		if e != nil {
			t.Fatal(e)
		}
		for _, x := range xs {
			if x.ID == id {
				return x
			}
		}
		t.Fatal("missing")
		return SkillView{}
	}
	old := view()
	if old.Revision != 1 {
		t.Fatal(old)
	}
	if e = s.SetSkillEnabled(Admin, id, true); e != nil {
		t.Fatal(e)
	}
	if e = s.SetSkillGrant(Admin, id, p.Name, true); e != nil {
		t.Fatal(e)
	}
	if e = s.UpdateSkill(Admin, id, 1, makeInput(2)); e == nil {
		t.Fatal("updated enabled")
	}
	if e = s.SetSkillEnabled(Admin, id, false); e != nil {
		t.Fatal(e)
	}
	if e = s.UpdateSkill(p, id, 1, makeInput(2)); !errors.Is(e, ErrDenied) {
		t.Fatal(e)
	}
	if e = s.UpdateSkill(Admin, id, 1, makeInput(2)); e != nil {
		t.Fatal(e)
	}
	v := view()
	if v.Revision != 2 || v.Enabled || len(v.Agents) != 0 || old.Entry.URI == v.Entry.URI {
		t.Fatal(v)
	}
	if _, e = s.ReadSkillFile(Admin, old.Entry.URI); !errors.Is(e, ErrNotFound) {
		t.Fatal("old URI resurrected", e)
	}
	if e = s.UpdateSkill(Admin, id, 1, makeInput(3)); e == nil {
		t.Fatal("stale revision accepted")
	}
	if e = s.RollbackSkill(Admin, id, 2, 1); e != nil {
		t.Fatal(e)
	}
	v = view()
	if v.Revision != 3 || v.Entry.URI == old.Entry.URI || v.Enabled || len(v.Agents) != 0 {
		t.Fatal(v)
	}
	for i, f := range v.Entry.Resources {
		if f.Digest != old.Entry.Resources[i].Digest {
			t.Fatal("rollback digest differs")
		}
	}
	for _, f := range v.Entry.Resources {
		if f.Size == 3 {
			actual, e := s.ReadSkillFile(Admin, f.URI)
			if e != nil || !bytes.Equal(actual.Data, []byte{1, 0, 255}) {
				t.Fatal("binary rollback failed", e)
			}
		}
	}
	for r := int64(3); r <= 8; r++ {
		if e = s.UpdateSkill(Admin, id, r, makeInput(byte(r))); e != nil {
			t.Fatal(e)
		}
	}
	h, e := s.SkillHistory(Admin, id)
	if e != nil || len(h) != 5 || h[0].Revision != 8 || h[4].Revision != 4 {
		t.Fatal(h, e)
	}
	if _, e = s.SkillHistory(p, id); !errors.Is(e, ErrDenied) {
		t.Fatal(e)
	}
	if e = s.DeleteSkill(Admin, id); e != nil {
		t.Fatal(e)
	}
	h, e = s.SkillHistory(Admin, id)
	if e != nil || len(h) != 0 {
		t.Fatal("orphan history", e)
	}
}

package engine

import (
	"path/filepath"
	"testing"
)

func TestTerminalWaitSettings(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.TerminalWaitSeconds() != 60 {
		t.Fatal("default")
	}
	if e := s.SetTerminalWaitSeconds(Principal{}, 90); e == nil {
		t.Fatal("non-owner wrote")
	}
	if e := s.SetTerminalWaitSeconds(Admin, 0); e == nil {
		t.Fatal("invalid timeout")
	}
	if e := s.SetTerminalWaitSeconds(Admin, 45); e != nil || s.TerminalWaitSeconds() != 45 {
		t.Fatal(e)
	}
}

func TestOldTerminalWaitSettingIsCapped(t *testing.T) {
	s, e := Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if e = writePrivateAtomic(filepath.Join(s.Dir, "terminal-wait-seconds"), []byte("300\n")); e != nil {
		t.Fatal(e)
	}
	if s.TerminalWaitSeconds() != 60 {
		t.Fatal(s.TerminalWaitSeconds())
	}
	if e = s.SetTerminalWaitSeconds(Admin, 61); e == nil {
		t.Fatal("accepted setting beyond hard cap")
	}
}

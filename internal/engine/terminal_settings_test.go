package engine

import "testing"

func TestTerminalWaitSettings(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.TerminalWaitSeconds() != 300 {
		t.Fatal("default")
	}
	if e := s.SetTerminalWaitSeconds(Principal{}, 90); e == nil {
		t.Fatal("non-owner wrote")
	}
	if e := s.SetTerminalWaitSeconds(Admin, 0); e == nil {
		t.Fatal("invalid timeout")
	}
	if e := s.SetTerminalWaitSeconds(Admin, 90); e != nil || s.TerminalWaitSeconds() != 90 {
		t.Fatal(e)
	}
}

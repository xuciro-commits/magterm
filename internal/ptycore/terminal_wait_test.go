package ptycore

import (
	"strings"
	"testing"
)

func TestTerminalWaitCommand(t *testing.T) {
	cmd, e := TerminalWaitCommand("C:\\A B's\\magterm-agent.exe", "选择一或二", "abc", 300)
	if e != nil || !strings.Contains(cmd, "B''s") || !strings.Contains(cmd, " 300 'abc'") || strings.Contains(cmd, "选择") {
		t.Fatal(cmd, e)
	}
	if _, e := TerminalWaitCommand("exe", "bad\x1b[2J", "abc", 300); e == nil {
		t.Fatal("control character")
	}
	if _, e := TerminalWaitCommand("exe", "question", "abc", 0); e == nil {
		t.Fatal("bad timeout")
	}
}

package main

import (
	"strings"
	"testing"
)

func TestRenderUserUnit(t *testing.T) {
	v, e := renderUserUnit("/home/a b/bin/magterm", "/home/a b/.magterm")
	if e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{`ExecStart="/home/a b/bin/magterm" serve`, `Environment="MAGTERM_HOME=/home/a b/.magterm"`, "Restart=always", "WantedBy=default.target"} {
		if !strings.Contains(v, want) {
			t.Fatal(want, v)
		}
	}
	if _, e = renderUserUnit("/tmp/a\nExecStart=/bin/sh", "/tmp/state"); e == nil {
		t.Fatal("unit directive injection")
	}
}

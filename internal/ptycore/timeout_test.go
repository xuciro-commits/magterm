package ptycore

import "testing"

func TestResolveExecTimeoutContract(t *testing.T) {
	for _, tc := range []struct {
		n            *int
		no, bg, keep bool
		want         int
	}{{nil, false, false, false, 600}, {nil, true, false, false, 0}, {nil, false, true, false, 0}, {nil, false, false, true, 0}, {new(int), false, false, false, 0}, {func() *int { x := 2; return &x }(), false, true, false, 2}, {func() *int { x := 2; return &x }(), true, false, false, 0}} {
		got, e := ResolveExecTimeout(tc.n, tc.no, tc.bg, tc.keep)
		if e != nil || got != tc.want {
			t.Fatal(got, e, tc.want)
		}
	}
	neg := -1
	if _, e := ResolveExecTimeout(&neg, false, false, false); e == nil {
		t.Fatal("negative timeout accepted")
	}
}

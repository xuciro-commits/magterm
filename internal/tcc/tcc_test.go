package tcc

import (
	"runtime"
	"testing"
)

func TestInspectNonBlocking(t *testing.T) {
	st, err := Inspect(false)
	if err != nil {
		t.Fatalf("Inspect(false) failed: %v", err)
	}
	if st.PID <= 0 || st.ResponsiblePID <= 0 {
		t.Fatalf("unexpected PID values: %+v", st)
	}
	if runtime.GOOS == "darwin" {
		if !st.Supported {
			t.Fatalf("expected Supported=true on darwin")
		}
		t.Logf("tcc status: %+v", st)
	}
}

package endpoint

import "testing"

func TestVisibleWaitMarker(t *testing.T) {
	j := &ManagedJob{waitID: "nonce"}
	j.observeVisibleWait([]byte("MAGTERM_INPUT_RESULT another answered Zg=="))
	if !j.HasVisibleWait() {
		t.Fatal("foreign marker")
	}
	j.observeVisibleWait([]byte("MAGTERM_INPUT_RES"))
	j.observeVisibleWait([]byte("ULT nonce timed_"))
	if !j.HasVisibleWait() {
		t.Fatal("partial marker")
	}
	j.observeVisibleWait([]byte("out "))
	if j.HasVisibleWait() {
		t.Fatal("timeout did not release wait")
	}
}

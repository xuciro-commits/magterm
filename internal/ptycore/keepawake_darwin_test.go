//go:build darwin

package ptycore

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestHoldSystemAwakeRegistersAndReleasesIOKitAssertion(t *testing.T) {
	label := fmt.Sprintf("Magterm keepawake fixture pid=%d", os.Getpid())
	release := HoldSystemAwake(label)
	cleaned := false
	t.Cleanup(func() {
		if !cleaned {
			release()
		}
	})

	out, err := exec.Command("/usr/bin/pmset", "-g", "assertions").CombinedOutput()
	if err != nil {
		t.Fatalf("pmset -g assertions: %v: %s", err, string(out))
	}
	text := string(out)
	if !strings.Contains(text, label) || !strings.Contains(text, "PreventUserIdleSystemSleep") {
		t.Fatalf("expected active PreventUserIdleSystemSleep assertion %q in pmset output:\n%s", label, text)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, label) && strings.Contains(line, "PreventUserIdleDisplaySleep") {
			t.Fatalf("must not block display sleep on screen lock: %s", line)
		}
	}

	release()
	release()
	cleaned = true

	after, err := exec.Command("/usr/bin/pmset", "-g", "assertions").CombinedOutput()
	if err != nil {
		t.Fatalf("pmset -g assertions after release: %v: %s", err, string(after))
	}
	if strings.Contains(string(after), label) {
		t.Fatalf("assertion still held after release:\n%s", string(after))
	}
}

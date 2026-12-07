package gateway

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"magterm/internal/engine"
	"magterm/internal/ptycore"
)

func TestYieldCeilingSingleSource(t *testing.T) {
	if engine.MaxYieldMs != ptycore.MaxYieldMs || engine.DefaultYieldMs != ptycore.DefaultYieldMs || MaxMCPYieldMs != ptycore.MaxYieldMs {
		t.Fatalf("yield ceiling diverged from ptycore: engine=%d/%d gateway=%d ptycore=%d/%d", engine.DefaultYieldMs, engine.MaxYieldMs, MaxMCPYieldMs, ptycore.DefaultYieldMs, ptycore.MaxYieldMs)
	}
	for file, want := range map[string]string{
		"poly_agent.py": fmt.Sprintf("min(value,%d)", ptycore.MaxYieldMs),
		"poly_agent.js": fmt.Sprintf("Math.min(n,%d)", ptycore.MaxYieldMs),
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.NewReplacer(" ", "", "\t", "").Replace(string(b)), want) {
			t.Fatalf("%s ceiling diverged from ptycore.MaxYieldMs=%d: missing %q", file, ptycore.MaxYieldMs, want)
		}
	}
}

package gateway

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
)

func TestPolyLargeOutputCursorAndZeroYield(t *testing.T) {
	// The 300ms first-byte deadline is a latency contract, not a throughput
	// benchmark. Keep it outside the parallel fixture load; do not relax
	// the first-byte, zero-yield or byte-preservation assertions.
	for _, kind := range []string{"python_cmd", "node_cmd"} {
		t.Run(kind, func(t *testing.T) {
			s, node, cleanup := startMutualPolyAgent(t, kind)
			defer cleanup()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			call := func(tool string, args map[string]any) ToolReply {
				t.Helper()
				args["node"] = node
				b, _ := json.Marshal(args)
				r, e := Local(s, engine.Admin)(ctx, tool, b)
				if e != nil || r.IsError {
					t.Fatalf("%s failed: %v %.180s", tool, e, r.Text)
				}
				return r
			}
			start := time.Now()
			r := call("exec", map[string]any{"command": "sleep 1; printf done", "yield_ms": 0})
			if time.Since(start) > 750*time.Millisecond || !strings.Contains(r.Text, "state=running") {
				t.Fatal("explicit zero did not yield", r.Text)
			}
			phased := call("exec", map[string]any{"command": "printf early; sleep 1; printf late", "yield_ms": 0})
			phasedID := extractMutualJobID(phased.Text)
			if phasedID == "" {
				t.Fatal("missing phased job")
			}
			earlyStart := time.Now()
			phase := call("io", map[string]any{"id": phasedID, "cursor": 0, "yield_ms": 300})
			if time.Since(earlyStart) > 750*time.Millisecond || !strings.Contains(phase.Text, "state=running") || !strings.HasSuffix(phase.Text, "early") {
				t.Fatalf("first-byte stalled: %.180s", phase.Text)
			}
			r = call("exec", map[string]any{"command": "head -c 1048576 /dev/zero | tr '\\000' X", "yield_ms": 3000})
			id := extractMutualJobID(r.Text)
			if id == "" {
				t.Fatal("missing id")
			}
			next := regexp.MustCompile(`next_cursor=([0-9]+)`)
			var output strings.Builder
			var cursor int
			for i := 0; i < 8; i++ {
				hdr, body, ok := strings.Cut(r.Text, "\n")
				if !ok {
					t.Fatal("missing output")
				}
				m := next.FindStringSubmatch(hdr)
				if len(m) != 2 {
					t.Fatal("missing cursor", hdr)
				}
				n, _ := strconv.Atoi(m[1])
				if n-cursor != len(body) {
					t.Fatalf("cursor skipped bytes: %d -> %d; returned %d", cursor, n, len(body))
				}
				output.WriteString(body)
				cursor = n
				if strings.Contains(hdr, "more=false") {
					break
				}
				r = call("io", map[string]any{"id": id, "cursor": cursor, "yield_ms": 1000})
			}
			if output.Len() != 1048576 || output.String() != strings.Repeat("X", 1048576) {
				t.Fatal("large output corrupted", output.Len())
			}
			t.Logf("%s: exact 1 MiB continuation and zero-yield", kind)
		})
	}
}

func TestPolyExecTimeoutContract(t *testing.T) {
	// This fixture owns its store, listeners and child processes.
	t.Parallel()
	for _, kind := range []string{"python_cmd", "node_cmd"} {
		t.Run(kind, func(t *testing.T) {
			s, node, cleanup := startMutualPolyAgent(t, kind)
			defer cleanup()
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			call := func(args map[string]any) (ToolReply, error) {
				args["node"] = node
				b, _ := json.Marshal(args)
				return Local(s, engine.Admin)(ctx, "exec", b)
			}
			start := time.Now()
			r, e := call(map[string]any{"command": "sleep 4; printf unexpected", "timeout_s": 1, "yield_ms": 4000})
			if e != nil || !r.IsError || !strings.Contains(r.Text, "state=timed_out") || strings.Contains(r.Text, "unexpected") || time.Since(start) > 3500*time.Millisecond {
				t.Fatal("timeout", r.Text, e)
			}
			r, e = call(map[string]any{"command": "sleep 1.2; printf allowed", "timeout_s": 1, "no_timeout": true, "yield_ms": 3000})
			if e != nil || r.IsError || !strings.Contains(r.Text, "allowed") {
				t.Fatal("no_timeout", r.Text, e)
			}
			start = time.Now()
			r, e = call(map[string]any{"command": "sleep 1", "background": true})
			if e != nil || r.IsError || !strings.Contains(r.Text, "state=running") || time.Since(start) > 750*time.Millisecond {
				t.Fatal("background", r.Text, e)
			}
		})
	}
}

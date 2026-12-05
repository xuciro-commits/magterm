package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

// Opt-in wall-clock AX benchmark; excluded from routine unit tests.
func TestAXLongWaitBenchmark(t *testing.T) {
	if os.Getenv("MAGTERM_AX_LONG_BENCH") != "1" {
		t.Skip("set MAGTERM_AX_LONG_BENCH=1 for 60s/300s wall-clock comparison")
	}
	type result struct {
		calls, bytes, structured int
		elapsed                  time.Duration
		err                      error
	}
	for _, seconds := range []int{60, 300} {
		t.Run(fmt.Sprintf("%ds", seconds), func(t *testing.T) {
			t.Parallel()
			run := func(mode string) result {
				start := time.Now()
				var result result
				s, e := engine.Open(t.TempDir())
				if e != nil {
					result.err = e
					return result
				}
				defer s.Close()
				if _, e = s.AddWorkspace(engine.Admin, engine.Workspace{Name: "work", Root: t.TempDir()}); e != nil {
					result.err = e
					return result
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(seconds+40)*time.Second)
				defer cancel()
				d := Local(s, engine.Admin)
				call := func(name string, args map[string]any) (ToolReply, error) {
					b, _ := json.Marshal(args)
					r, e := d(ctx, name, b)
					result.calls++
					if e == nil {
						res := r.MCPResult()
						for _, c := range res.Content {
							if text, ok := c.(*mcp.TextContent); ok {
								result.bytes += len(text.Text)
							}
						}
						if res.StructuredContent != nil {
							b, _ := json.Marshal(res.StructuredContent)
							result.structured += len(b)
						}
						if r.IsError {
							e = fmt.Errorf("unexpected error: %s", r.Text)
						}
					}
					return r, e
				}
				cmd := fmt.Sprintf("i=0; while [ $i -lt %d ]; do sleep 1; printf 'progress\\n'; i=$((i+1)); done", seconds)
				r, e := call("exec", map[string]any{"workspace": "work", "command": cmd, "yield_ms": 0, "timeout_s": seconds + 30})
				if e != nil {
					result.err = e
					return result
				}
				id := extractMutualJobID(r.Text)
				if id == "" {
					result.err = fmt.Errorf("missing job %s", r.Text)
					return result
				}
				var cursor int64
				if v, e := strconv.ParseInt(extractHeaderToken(r.Text, "next_cursor="), 10, 64); e == nil {
					cursor = v
				}
				for {
					args := map[string]any{"id": id, "yield_ms": 15000}
					if mode == "status" {
						args["stream"] = "status"
					} else {
						args["cursor"] = cursor
					}
					r, e = call("io", args)
					if e != nil {
						result.err = e
						return result
					}
					if mode != "status" {
						cursor, e = strconv.ParseInt(extractHeaderToken(r.Text, "next_cursor="), 10, 64)
						if e != nil {
							result.err = e
							return result
						}
					}
					if strings.Contains(r.Text, "state=succeeded") {
						break
					}
				}
				if mode == "status" {
					r, e = call("io", map[string]any{"id": id, "cursor": 0, "yield_ms": 0})
					if e != nil || strings.Count(r.Text, "progress\n") < seconds-1 {
						result.err = fmt.Errorf("final log recovery failed %v", e)
						return result
					}
				}
				_, sl, e := s.ReadJobStream(engine.Admin, id, 0, 1<<20, "all")
				if e != nil || strings.Count(string(sl.Stdout), "progress\n") != seconds {
					result.err = fmt.Errorf("raw log mismatch %v", e)
				}
				result.elapsed = time.Since(start)
				return result
			}
			var baseline, status result
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); baseline = run("output") }()
			go func() { defer wg.Done(); status = run("status") }()
			wg.Wait()
			if baseline.err != nil || status.err != nil {
				t.Fatal(baseline.err, status.err)
			}
			t.Logf("AX wall=%ds output-follow calls=%d text=%d structured=%d elapsed=%s status-follow+raw-final calls=%d text=%d structured=%d elapsed=%s", seconds, baseline.calls, baseline.bytes, baseline.structured, baseline.elapsed, status.calls, status.bytes, status.structured, status.elapsed)
			if status.calls*5 > baseline.calls {
				t.Fatalf("status query did not reduce calls >=80%%: %d -> %d", baseline.calls, status.calls)
			}
		})
	}
}

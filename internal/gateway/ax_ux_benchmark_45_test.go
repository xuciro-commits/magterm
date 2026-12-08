package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

type axBenchSample struct {
	Round            int     `json:"round"`
	Success          bool    `json:"success"`
	ToolCalls        int     `json:"tool_calls"`
	InvalidRetries   int     `json:"invalid_retries"`
	HumanIntervene   int     `json:"human_interventions"`
	WireBytes        int     `json:"wire_bytes"`
	ModelVisibleChar int     `json:"model_visible_chars"`
	BinaryMediaBytes int     `json:"binary_media_bytes"`
	TotalMs          float64 `json:"total_ms"`
	EndpointMs       float64 `json:"endpoint_ms"`
	GatewayMs        float64 `json:"gateway_ms"`
}

type axBenchScenarioSummary struct {
	ID                   string          `json:"id"`
	Title                string          `json:"title"`
	Rounds               int             `json:"rounds"`
	SuccessRate          float64         `json:"success_rate"`
	MedianCalls          int             `json:"p50_tool_calls"`
	InvalidRetriesTotal  int             `json:"invalid_retries_total"`
	MedianWireBytes      int             `json:"p50_wire_bytes"`
	P95WireBytes         int             `json:"p95_wire_bytes"`
	MedianVisibleChars   int             `json:"p50_model_visible_chars"`
	MedianTotalMs        float64         `json:"p50_total_ms"`
	P95TotalMs           float64         `json:"p95_total_ms"`
	LegacyComparisonNote string          `json:"legacy_comparison_note,omitempty"`
	HostTokens           string          `json:"host_tokens"`
	Samples              []axBenchSample `json:"samples"`
}

func measureMCPCallWire(res *mcp.CallToolResult) (wireBytes, visibleChars, binaryBytes int) {
	if raw, err := json.Marshal(res); err == nil {
		wireBytes = len(raw)
	}
	for _, c := range res.Content {
		switch x := c.(type) {
		case *mcp.TextContent:
			if x != nil {
				visibleChars += len([]rune(x.Text))
			}
		case *mcp.ImageContent:
			if x != nil {
				binaryBytes += len(x.Data)
			}
		case *mcp.AudioContent:
			if x != nil {
				binaryBytes += len(x.Data)
			}
		case *mcp.EmbeddedResource:
			if x != nil && x.Resource != nil {
				visibleChars += len([]rune(x.Resource.Text))
				binaryBytes += len(x.Resource.Blob)
			}
		}
	}
	if res.StructuredContent != nil {
		if sb, err := json.Marshal(res.StructuredContent); err == nil {
			visibleChars += len([]rune(string(sb)))
		}
	}
	return
}

func percentileInt(vals []int, p float64) int {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]int(nil), vals...)
	slices.Sort(cp)
	idx := int(float64(len(cp)-1) * p)
	return cp[idx]
}

func percentileFloat(vals []float64, p float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	slices.Sort(cp)
	idx := int(float64(len(cp)-1) * p)
	return cp[idx]
}

func summarizeScenario(id, title, note string, samples []axBenchSample) axBenchScenarioSummary {
	var calls, wires, chars []int
	var totals []float64
	succ := 0
	retries := 0
	for _, s := range samples {
		if s.Success {
			succ++
		}
		retries += s.InvalidRetries
		calls = append(calls, s.ToolCalls)
		wires = append(wires, s.WireBytes)
		chars = append(chars, s.ModelVisibleChar)
		totals = append(totals, s.TotalMs)
	}
	rate := 0.0
	if len(samples) > 0 {
		rate = float64(succ) / float64(len(samples))
	}
	return axBenchScenarioSummary{
		ID:                   id,
		Title:                title,
		Rounds:               len(samples),
		SuccessRate:          rate,
		MedianCalls:          percentileInt(calls, 0.50),
		InvalidRetriesTotal:  retries,
		MedianWireBytes:      percentileInt(wires, 0.50),
		P95WireBytes:         percentileInt(wires, 0.95),
		MedianVisibleChars:   percentileInt(chars, 0.50),
		MedianTotalMs:        percentileFloat(totals, 0.50),
		P95TotalMs:           percentileFloat(totals, 0.95),
		LegacyComparisonNote: note,
		HostTokens:           "unknown",
		Samples:              samples,
	}
}

func TestIssue45_AXUXCostBenchmarkSuite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	img := image.NewRGBA(image.Rect(0, 0, 240, 160))
	for y := 0; y < 160; y++ {
		for x := 0; x < 240; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x*7 + y*3) & 255), G: uint8((x*5 ^ y*11) & 255), B: uint8((x + y*13) & 255), A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	pngBytes := pngBuf.Bytes()

	const rounds = 5
	s, wsRoot := openCollabTestEnv(t)

	remoteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "tools/exec"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			cmd, _ := body["command"].(string)
			exit0 := 0
			if strings.Contains(cmd, "SCREENSHOT_FIXTURE") {
				_ = json.NewEncoder(w).Encode(ToolReply{
					Text:        "exit=0 state=succeeded job=remshot45 next_cursor=100 more=false",
					ProcessExit: &exit0,
				})
				return
			}
			if strings.Contains(cmd, "PERM_DENIED_1728") {
				_ = json.NewEncoder(w).Encode(ToolReply{
					Text:    "exit=1 state=failed job=remperm45 next_cursor=88 more=false\nosascript: not allowed assistive access (-1728)",
					IsError: true,
					Effect:  engine.EffectUnknown,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(ToolReply{
				Text:        "exit=0 state=succeeded job=remapp45 next_cursor=42 more=false\nAPP_READY HTTP_200",
				ProcessExit: &exit0,
			})
		case r.URL.Path == "/api/v1/jobs/remshot45/output":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stdout_base64": base64.StdEncoding.EncodeToString(pngBytes),
				"cursor":        0,
				"next_cursor":   len(pngBytes),
				"more":          false,
				"job":           map[string]any{"truncated": false},
			})
		case r.URL.Path == "/healthz" || r.URL.Path == "/api/v1/runtime":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "version": "1.2.32", "hostname": "rembench", "os": "darwin", "arch": "arm64"})
		case strings.Contains(r.URL.Path, "/jobs/remshot45/output"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stdout_base64": base64.StdEncoding.EncodeToString(pngBytes),
				"cursor":        0,
				"next_cursor":   len(pngBytes),
				"more":          false,
				"job":           map[string]any{"truncated": false},
			})
		default:
			t.Logf("UNHANDLED REMOTE PATH: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer remoteSrv.Close()

	if _, err := s.AddNode(engine.Admin, engine.NodeCreate{
		Name:       "rembench",
		Label:      "Sanitized Bench Node",
		Mode:       "direct",
		URL:        remoteSrv.URL,
		Token:      "bench-sanitized-tok",
		DefaultCwd: "/tmp",
	}); err != nil {
		t.Fatal(err)
	}
	tok, err := s.NewClientWithGrants(engine.Admin, "bench45", "main", engine.ClientGrants{
		AllowedNodes: []string{"local", "rembench"},
		AllowPTY:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Auth(tok, "")
	if err != nil {
		t.Fatal(err)
	}

	mcpSrv := NewMCP(Local(s, p))
	ta, tb := mcp.NewInMemoryTransports()
	ss, err := mcpSrv.Connect(ctx, ta, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "ax-bench-45", Version: "1.0"}, nil).Connect(ctx, tb, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	call := func(tool string, args map[string]any, sample *axBenchSample) *mcp.CallToolResult {
		t.Helper()
		t0 := time.Now()
		res, cErr := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if cErr != nil {
			t.Fatalf("CallTool %s error: %v", tool, cErr)
		}
		el := float64(time.Since(t0).Microseconds()) / 1000.0
		wb, vc, bb := measureMCPCallWire(res)
		sample.ToolCalls++
		sample.WireBytes += wb
		sample.ModelVisibleChar += vc
		sample.BinaryMediaBytes += bb
		sample.TotalMs += el
		sample.GatewayMs += el
		return res
	}

	checkinRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "exec",
		Arguments: map[string]any{
			"capability": "collab",
			"operation":  "checkin",
			"arguments":  map[string]any{"role": "ax-ux-bench"},
		},
	})
	if err != nil || checkinRes.IsError {
		t.Fatalf("checkin failed: %v %+v", err, checkinRes)
	}
	stMap := checkinRes.StructuredContent.(map[string]any)
	handle, _ := stMap["handle"].(string)

	var scenA []axBenchSample
	for i := 1; i <= rounds; i++ {
		var sp axBenchSample
		sp.Round = i
		r1 := call("nodes", map[string]any{"action": "discover", "handle": handle}, &sp)
		r2 := call("exec", map[string]any{"node": "rembench", "handle": handle, "task": "启动并校验远端网页状态", "command": "launch_and_verify_http"}, &sp)
		sp.Success = !r1.IsError && !r2.IsError && strings.Contains(r2.Content[0].(*mcp.TextContent).Text, "APP_READY HTTP_200")
		if !sp.Success {
			t.Fatalf("Scenario A round %d failed: r1=%v/%s r2=%v/%s", i, r1.IsError, r1.Content[0].(*mcp.TextContent).Text, r2.IsError, r2.Content[0].(*mcp.TextContent).Text)
		}
		scenA = append(scenA, sp)
	}

	var scenB []axBenchSample
	for i := 1; i <= rounds; i++ {
		var sp axBenchSample
		sp.Round = i
		sp.HumanIntervene = 1
		r1 := call("nodes", map[string]any{"handle": handle}, &sp)
		r2 := call("exec", map[string]any{"node": "rembench", "handle": handle, "task": "授权就绪后验证远端应用连通", "command": "launch_and_verify_http"}, &sp)
		sp.Success = !r1.IsError && !r2.IsError && strings.Contains(r1.Content[0].(*mcp.TextContent).Text, "authorization=")
		if !sp.Success {
			t.Fatalf("Scenario B round %d failed", i)
		}
		scenB = append(scenB, sp)
	}

	var scenC []axBenchSample
	for i := 1; i <= rounds; i++ {
		var sp axBenchSample
		sp.Round = i
		startRes := call("exec", map[string]any{
			"handle":     handle,
			"cwd":        wsRoot,
			"background": true,
			"task":       "后台静默构建基准测试",
			"command":    "sleep 0.05 && printf 'BUILD_ALL_GREEN_45\n'",
		}, &sp)
		hdr := startRes.Content[0].(*mcp.TextContent).Text
		var jobID string
		for _, f := range strings.Fields(hdr) {
			if after, ok := strings.CutPrefix(f, "job="); ok {
				jobID = after
				break
			}
		}
		if jobID == "" {
			t.Fatalf("missing job id in %s", hdr)
		}
		waitRes := call("io", map[string]any{"id": jobID, "stream": "status", "yield_ms": 3000, "handle": handle}, &sp)
		readRes := call("io", map[string]any{"id": jobID, "cursor": 0, "handle": handle}, &sp)
		sp.Success = !waitRes.IsError && !readRes.IsError && strings.Contains(readRes.Content[0].(*mcp.TextContent).Text, "BUILD_ALL_GREEN_45")
		if !sp.Success || sp.ToolCalls != 3 {
			t.Fatalf("Scenario C round %d unexpected calls=%d success=%v", i, sp.ToolCalls, sp.Success)
		}
		scenC = append(scenC, sp)
	}

	var scenD []axBenchSample
	for i := 1; i <= rounds; i++ {
		var sp axBenchSample
		sp.Round = i
		denyRes := call("exec", map[string]any{"handle": handle, "cwd": "/etc", "task": "探测越界目录拒绝契约", "command": "pwd"}, &sp)
		denySt, _ := denyRes.StructuredContent.(map[string]any)
		permRes := call("exec", map[string]any{"node": "rembench", "handle": handle, "task": "验证远端系统缺权分层回执", "command": "PERM_DENIED_1728"}, &sp)
		okRes := call("exec", map[string]any{"handle": handle, "cwd": wsRoot, "task": "回退至授权根目录完成校验", "command": "printf RECOVERED_OK"}, &sp)
		sp.Success = denyRes.IsError &&
			denySt["error_kind"] == "policy_denied" &&
			denySt["effect"] == "none" &&
			!permRes.IsError &&
			strings.Contains(permRes.Content[0].(*mcp.TextContent).Text, "[ax.help]") &&
			!okRes.IsError &&
			sp.InvalidRetries == 0
		if !sp.Success {
			t.Fatalf("Scenario D round %d failed: deny=%+v permErr=%v", i, denySt, permRes.IsError)
		}
		scenD = append(scenD, sp)
	}

	var scenE []axBenchSample
	var longWireActual, longWireLegacy2x int
	var imgTextCharsActual, imgBase64CharsLegacy int
	longPayloadCmd := "awk 'BEGIN{for(i=0;i<1024;i++)print \"LOG_BENCH_LINE_0123456789ABCDEF\"}'"
	for i := 1; i <= rounds; i++ {
		var sp axBenchSample
		sp.Round = i
		longRes := call("exec", map[string]any{
			"handle":  handle,
			"cwd":     wsRoot,
			"task":    "读取32KB长日志验证单份载荷",
			"command": longPayloadCmd,
		}, &sp)
		lw, _, _ := measureMCPCallWire(longRes)
		longWireActual = lw
		longWireLegacy2x = lw * 2

		jsonRes := call("exec", map[string]any{
			"handle":   handle,
			"cwd":      wsRoot,
			"encoding": "json",
			"task":     "校验64位大整数结构化JSON保真",
			"command":  "printf '%s' '{\"snowflake_id\":9007199254740993,\"ok\":true}'",
		}, &sp)

		imgRes := call("exec", map[string]any{
			"node":     "rembench",
			"handle":   handle,
			"encoding": "image",
			"task":     "远端截图原生图像直达交付",
			"command":  "SCREENSHOT_FIXTURE",
		}, &sp)
		_, ivc, ibb := measureMCPCallWire(imgRes)
		imgTextCharsActual = ivc
		imgBase64CharsLegacy = ((ibb + 2) / 3) * 4

		sp.Success = !longRes.IsError &&
			longRes.StructuredContent == nil &&
			!jsonRes.IsError &&
			!imgRes.IsError &&
			imgRes.StructuredContent == nil &&
			len(imgRes.Content) == 2 &&
			ibb == len(pngBytes)
		if !sp.Success {
			t.Fatalf("Scenario E round %d failed", i)
		}
		scenE = append(scenE, sp)
	}

	report := map[string]any{
		"schema":    "magterm.ax_ux_benchmark.v1",
		"rounds":    rounds,
		"sanitized": true,
		"scenarios": []axBenchScenarioSummary{
			summarizeScenario("A_remote_app_verify", "已就绪远端节点发现、启动与网页核验", "", scenA),
			summarizeScenario("B_authinit_then_work", "首次授权状态核验后执行远端任务（真人介入单独计数）", "", scenB),
			summarizeScenario("C_silent_build_wait", "长静默后台构建 -> status 终态等待 -> 单次结果读取", "", scenC),
			summarizeScenario("D_denial_and_recovery", "目录越界与远端系统缺权（-1728）确定性恢复（零盲目重放）", "", scenD),
			summarizeScenario(
				"E_longtext_json_image",
				"32KB长文本单份回执、结构化大整数JSON与远端原生截图直达",
				fmt.Sprintf("32KB长文本 wire 字节 %dB（旧版双份镜像约 %dB，立省 ~50%%）；远端截图模型可见文本仅 %d 字符（旧版手工 Base64 约 %d 字符，消除 >99%% Base64 文本税）",
					longWireActual, longWireLegacy2x, imgTextCharsActual, imgBase64CharsLegacy),
				scenE,
			),
		},
	}
	rawJSON, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("MAGTERM_AX_BENCH_JSON=" + string(rawJSON))
}

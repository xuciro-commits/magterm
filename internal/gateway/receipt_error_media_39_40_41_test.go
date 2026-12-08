package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

func TestIssue39_40_41_ReceiptDeduplicationErrorStratificationAndRemoteNativeMedia(t *testing.T) {
	// 1. #39: Large (>2KB) ordinary process output omits synthetic structuredContent so
	// stdout is sent once across the wire without hiding stdout on structured-first hosts.
	exit0 := 0
	largeOut := "exit=0 elapsed=12ms cwd=/tmp job=deadbeef\n" + strings.Repeat("LONG_LOG_LINE_0123456789ABCDEF\n", 400) // > 12KB
	largeWire := (ToolReply{Text: largeOut, ProcessExit: &exit0}).MCPResult()
	if largeWire.IsError {
		t.Fatalf("unexpected error on exit 0")
	}
	if largeWire.StructuredContent != nil {
		t.Fatalf("expected nil StructuredContent on >2KB plain output to eliminate 2x wire duplication, got %T", largeWire.StructuredContent)
	}
	wireJSON, err := json.Marshal(largeWire)
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(wireJSON), "LONG_LOG_LINE_0123456789ABCDEF"); count != 400 {
		t.Fatalf("expected exact 1x stdout occurrence (400 lines), got %d", count)
	}

	// Short output with control metadata (e.g. live_io_pending) keeps structuredContent + text intact.
	ctrlWire := (ToolReply{
		Text:                "exit=0 job=short\nOK",
		ProcessExit:         &exit0,
		Structured:          map[string]any{"live_io_pending": []string{"s1"}},
		SyntheticStructured: true,
	}).MCPResult()
	stCtrl, ok := ctrlWire.StructuredContent.(map[string]any)
	if !ok || stCtrl["text"] == nil || stCtrl["live_io_pending"] == nil || stCtrl["process_exit"] != 0 {
		t.Fatalf("control metadata lost on short synthetic receipt: %+v", ctrlWire.StructuredContent)
	}

	// 2. #40: Legacy remote endpoint (v1.2.11 without process_exit JSON) returning exit=1 + (-1728)
	// must NOT become MCP IsError/INVALID_ARGUMENT, must preserve effect=unknown, and must attach OS permission guidance.
	legacyRep := ToolReply{
		Text:    "exit=1 state=failed job=89abcdef01234567 next_cursor=94 more=false\nosascript: execution error: System Events got an error: osascript is not allowed assistive access. (-1728)",
		IsError: true,
		Effect:  engine.EffectUnknown,
	}
	normalizeRemoteEndpointReply(&legacyRep)
	if legacyRep.ProcessExit == nil || *legacyRep.ProcessExit != 1 {
		t.Fatalf("failed to recover authoritative remote endpoint ProcessExit: %+v", legacyRep.ProcessExit)
	}
	legacyMCP := legacyRep.MCPResult()
	if legacyMCP.IsError {
		t.Fatalf("known remote nonzero process exit must not become MCP IsError")
	}
	legacyText := legacyMCP.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(legacyText, "effect=unknown") || !strings.Contains(legacyText, "[ax.help]") {
		t.Fatalf("expected effect=unknown and OS permission hint, got:\n%s", legacyText)
	}
	if st := legacyMCP.StructuredContent.(map[string]any); st["hint_kind"] != "os_permission_denied" || st["process_exit"] != 1 {
		t.Fatalf("unexpected structured hint on OS permission failure: %+v", st)
	}

	// #40: Dispatch error classification never leaks raw JSON-RPC protocol errors and stratifies error_kind + effect.
	cases := []struct {
		err        error
		wantKind   string
		wantEffect engine.Effect
	}{
		{engine.WithEffect(errors.New("json: unknown field \"bad\""), engine.EffectNone), "invalid_argument", engine.EffectNone},
		{engine.ErrDenied, "policy_denied", engine.EffectNone},
		{errors.New("dial tcp 127.0.0.1:18780: connect: connection refused"), "transport_unavailable", engine.EffectNone},
		{engine.WithEffect(errors.New("EOF after dispatch"), engine.EffectUnknown), "execution_outcome_unknown", engine.EffectUnknown},
	}
	for _, tc := range cases {
		classified := classifyToolDispatchError(tc.err)
		res := classified.MCPResult()
		if !res.IsError {
			t.Fatalf("expected IsError for %v", tc.err)
		}
		st, _ := res.StructuredContent.(map[string]any)
		if st["error_kind"] != tc.wantKind || st["effect"] != string(tc.wantEffect) {
			t.Fatalf("err=%v got st=%+v want kind=%s effect=%s", tc.err, st, tc.wantKind, tc.wantEffect)
		}
	}

	// 3. #41: Native image delivery omits synthetic StructuredContent (so no host masks ImageContent)
	// and works seamlessly across remote relay endpoints (even legacy v1.2.11 endpoints via base64 stream chunks).
	img := image.NewRGBA(image.Rect(0, 0, 16, 12))
	img.Set(2, 3, color.RGBA{R: 40, G: 180, B: 240, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	pngBytes := pngBuf.Bytes()

	fakeEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/jobs/remjob41/output" && r.URL.Query().Get("encoding") == "base64" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stdout_base64": base64.StdEncoding.EncodeToString(pngBytes),
				"cursor":        0,
				"next_cursor":   len(pngBytes),
				"more":          false,
				"job":           map[string]any{"truncated": false},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer fakeEndpoint.Close()

	rem := NewRemote(fakeEndpoint.URL, "tok")
	matRep, err := materializeRemoteTypedReply(
		context.Background(),
		rem,
		"exec",
		json.RawMessage(`{"command":"screencapture -t png -","encoding":"image"}`),
		ToolReply{Text: "exit=0 state=succeeded job=remjob41 next_cursor=99 more=false", ProcessExit: &exit0},
	)
	if err != nil {
		t.Fatalf("materializeRemoteTypedReply failed: %v", err)
	}
	imgMCP := matRep.MCPResult()
	if imgMCP.IsError || imgMCP.StructuredContent != nil {
		t.Fatalf("native image reply must have nil StructuredContent to prevent host masking, got err=%v st=%+v", imgMCP.IsError, imgMCP.StructuredContent)
	}
	if len(imgMCP.Content) != 2 {
		t.Fatalf("expected [TextContent, ImageContent], got %d items", len(imgMCP.Content))
	}
	metaTxt := imgMCP.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(metaTxt, "16x12") || strings.Contains(metaTxt, base64.StdEncoding.EncodeToString(pngBytes[:12])) {
		t.Fatalf("unexpected image metadata text: %s", metaTxt)
	}
	imgItem, ok := imgMCP.Content[1].(*mcp.ImageContent)
	if !ok || imgItem.MIMEType != "image/png" || !bytes.Equal(imgItem.Data, pngBytes) {
		t.Fatalf("native ImageContent mismatch")
	}
}

package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestRecordWriteShortReceiptAndLosslessReadback(t *testing.T) {
	s, _ := openCollabTestEnv(t)
	p := reliabilityClient(t, s, "receipt-agent")
	d := Local(s, p)
	ctx := engine.WithCollabStatelessHTTP(context.Background())

	checkin := reliabilityCall(t, d, ctx, "exec", map[string]any{
		"capability": "collab",
		"operation":  "checkin",
		"arguments":  map[string]any{"role": "receipt-verifier"},
	})
	handle, _ := checkin.Structured["handle"].(string)
	if handle == "" {
		t.Fatalf("expected checkin handle in Structured, got %+v", checkin.Structured)
	}

	largeBody := strings.Repeat("架构演进长文细节验证-", 120) // > 3,000 UTF-8 bytes

	// 1. memo/add omits large body in write receipt (>90% payload cut) while recording exact byte length.
	addRep := reliabilityCall(t, d, ctx, "exec", map[string]any{
		"capability": "memo",
		"operation":  "add",
		"handle":     handle,
		"request_id": "req-memo-compact-1",
		"arguments": map[string]any{
			"title": "长备忘短回执验证",
			"body":  largeBody,
		},
	})
	if strings.Contains(addRep.Text, largeBody[:64]) {
		t.Fatalf("memo/add write receipt echoed large body: len=%d", len(addRep.Text))
	}
	resMap := addRep.Structured["result"].(map[string]any)
	addedMemo := resMap["memo"].(engine.Memo)
	if !addedMemo.BodyOmitted || addedMemo.Body != "" || addedMemo.BodyBytes != len(largeBody) {
		t.Fatalf("unexpected compact memo receipt: %+v", addedMemo)
	}
	rawReceiptJSON, _ := json.Marshal(addRep)
	if len(rawReceiptJSON) > 1200 {
		t.Fatalf("expected compact write receipt <1200B, got %dB", len(rawReceiptJSON))
	}

	// 2. memo/get returns 100% lossless full body with BodyOmitted=false.
	getMemoRep := reliabilityCall(t, d, ctx, "exec", map[string]any{
		"capability": "memo",
		"operation":  "get",
		"arguments":  map[string]any{"id": addedMemo.ID},
	})
	fullMemo := getMemoRep.Structured["result"].(engine.Memo)
	if fullMemo.Body != largeBody || fullMemo.BodyOmitted {
		t.Fatalf("memo/get lost body fidelity: got len=%d want len=%d", len(fullMemo.Body), len(largeBody))
	}

	// 3. issue/create omits large body in write receipt while issue/get returns 100% lossless full body.
	issueCreateRep := reliabilityCall(t, d, ctx, "exec", map[string]any{
		"capability": "issue",
		"operation":  "create",
		"handle":     handle,
		"request_id": "req-issue-compact-1",
		"arguments": map[string]any{
			"title":  "长 Issue 短回执验证",
			"body":   largeBody,
			"labels": []string{"enhancement"},
		},
	})
	if strings.Contains(issueCreateRep.Text, largeBody[:64]) {
		t.Fatalf("issue/create write receipt echoed large body")
	}
	issueRes := issueCreateRep.Structured["result"].(map[string]any)
	createdIssue := issueRes["issue"].(engine.Memo)
	if !createdIssue.BodyOmitted || createdIssue.Body != "" || createdIssue.BodyBytes != len(largeBody) {
		t.Fatalf("unexpected compact issue receipt: %+v", createdIssue)
	}

	getIssueRep := reliabilityCall(t, d, ctx, "exec", map[string]any{
		"capability": "issue",
		"operation":  "get",
		"arguments":  map[string]any{"id": createdIssue.ID},
	})
	if !strings.Contains(getIssueRep.Text, largeBody) {
		t.Fatalf("issue/get failed lossless readback")
	}
}

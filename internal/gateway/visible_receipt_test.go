package gateway

import "testing"

func TestVisibleReceiptRequiresCapability(t *testing.T) {
	for _, act := range []string{"visible", "wait-input"} {
		if _, e := verifyVisibleReceipt(ToolReply{Text: "no active sessions"}, act); e == nil {
			t.Fatal("legacy response accepted")
		}
	}
	if _, e := verifyVisibleReceipt(ToolReply{Structured: map[string]any{"visible_session_v1": true}}, "visible"); e != nil {
		t.Fatal(e)
	}
}

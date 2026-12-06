package gateway

import (
	"strings"
	"testing"
)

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

func TestContinuousInteractionReceipt(t *testing.T) {
	old := ToolReply{Structured: map[string]any{"visible_wait_v1": true}}
	if _, e := verifyVisibleReceipt(old, "wait-input"); e == nil {
		t.Fatal("one-shot wait accepted")
	}
	if _, e := verifyInteractionReceipt(old); e == nil {
		t.Fatal("old endpoint accepted as interaction")
	}
	v := ToolReply{Structured: map[string]any{"visible_interaction_v1": true, "stream": "interaction"}, Text: "state=running id=abc node=win"}
	if rep, e := verifyVisibleReceipt(v, "wait-input"); e != nil {
		t.Fatal(e)
	} else if !strings.Contains(rep.Text, "continue io using next_cursor") || !strings.Contains(rep.Text, "AI chooses its own wait budget") || !strings.Contains(rep.Text, "No automatic host wake") {
		t.Fatal("missing live assistance contract", rep.Text)
	}
	if _, e := verifyInteractionReceipt(v); e != nil {
		t.Fatal(e)
	}
	if got := axResumeIO(v, "abc", 12, true); got != `io(node="win",id="abc",stream="interaction",cursor=12)` {
		t.Fatal(got)
	}
}

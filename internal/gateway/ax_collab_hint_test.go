package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestUnknownFieldHintCollabDirectRecovery(t *testing.T) {
	cases := []struct {
		field string
		raw   string
		want  string
	}{
		{"text", `{"capability":"collab","operation":"send","arguments":{"to":"chatgpt#1","text":"hi"}}`, `"body"`},
		{"title", `{"capability":"collab","operation":"checkin","arguments":{"title":"role"}}`, `"role"`},
		{"ack_ids", `{"capability":"collab","operation":"ack","arguments":{"ack_ids":["cm_1"]}}`, `"message_ids"`},
	}
	for _, tc := range cases {
		hint := unknownFieldHint(tc.field, json.RawMessage(tc.raw))
		if !strings.Contains(hint, tc.want) {
			t.Fatalf("field %q hint %q missing %q", tc.field, hint, tc.want)
		}
	}
}

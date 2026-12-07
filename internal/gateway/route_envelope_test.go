package gateway

import (
	"encoding/json"
	"testing"
)

func TestReadRouteEnvelopeHandleFallbackAppliesToAnyCapabilityButNodeStaysCatalogOnly(t *testing.T) {
	v := readRouteEnvelope(json.RawMessage(`{"capability":"memo","operation":"add","arguments":{"handle":"ch_x","node":"remote1"}}`))
	if v.Handle != "ch_x" {
		t.Fatalf("non-catalog arguments.handle must be read, got %q", v.Handle)
	}
	if v.Node != "" {
		t.Fatalf("non-catalog arguments.node must not steer trace routing, got %q", v.Node)
	}
	v = readRouteEnvelope(json.RawMessage(`{"capability":"catalog","arguments":{"handle":"ch_y","node":"remote2"}}`))
	if v.Handle != "ch_y" || v.Node != "remote2" {
		t.Fatalf("catalog fallback regressed: %+v", v)
	}
	v = readRouteEnvelope(json.RawMessage(`{"handle":"ch_top","capability":"memo","arguments":{"handle":"ch_arg"}}`))
	if v.Handle != "ch_top" {
		t.Fatalf("top-level handle must win, got %q", v.Handle)
	}
}

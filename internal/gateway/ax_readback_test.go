package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"magterm/internal/engine"
)

func TestReadAXObservationBoundaries(t *testing.T) {
	st, _ := openCollabTestEnv(t)
	pa := reliabilityClient(t, st, "alpha")
	pb := reliabilityClient(t, st, "beta")
	da := Local(st, pa)
	ctx := engine.WithCollabSession(context.Background(), "stdio_alpha")
	first := reliabilityCall(t, da, ctx, "exec", map[string]any{"command": "true"})
	ha := extractHeaderToken(first.Text, "handle=")
	if ha == "" {
		t.Fatalf("fixture needs a handle: %s", first.Text)
	}
	rep := reliabilityCall(t, da, ctx, "exec", map[string]any{"capability": "issue", "operation": "report", "handle": ha, "request_id": "readback-1", "arguments": map[string]any{"body": "READBACK_PROBE"}})
	if !strings.Contains(fmt.Sprint(rep.Structured), "issue.get id=AX-F") {
		t.Fatalf("report receipt must say how to read back: %v", rep.Structured)
	}

	list, err := st.ListAXObservations(engine.Admin, engine.AXQueryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	id := ""
	for _, o := range list.Items {
		if strings.Contains(o.AgentReport.Body, "READBACK_PROBE") {
			id = o.ID
		}
	}
	if id == "" {
		t.Fatal("submitted record not found in the ledger")
	}
	full, err := st.ReadAXObservation(context.Background(), engine.Admin, id)
	if err != nil || full.GatewayContext.WorkerID == "" {
		t.Fatalf("owner must see the full record with worker identity: %+v %v", full.GatewayContext, err)
	}

	own, err := st.ReadAXObservation(context.Background(), pa, id)
	if err != nil || own.GatewayContext.WorkerID != full.GatewayContext.WorkerID {
		t.Fatalf("submitter must read back its own full record: %+v %v", own.GatewayContext, err)
	}
	viaIssueGet := reliabilityCall(t, da, ctx, "exec", map[string]any{"capability": "issue", "operation": "get", "handle": ha, "arguments": map[string]any{"id": id}})
	if !strings.Contains(fmt.Sprint(viaIssueGet.Structured)+viaIssueGet.Text, "READBACK_PROBE") {
		t.Fatalf("issue.get must resolve AX-F ids: %s %v", viaIssueGet.Text, viaIssueGet.Structured)
	}

	other, err := st.ReadAXObservation(context.Background(), pb, id)
	if err != nil || !strings.Contains(other.AgentReport.Body, "READBACK_PROBE") {
		t.Fatalf("another client must read the reviewable report: %+v %v", other.AgentReport, err)
	}
	if other.GatewayContext.WorkerID != "" || len(other.SanitizedTraces.Calls) != 0 {
		t.Fatalf("another client must not see worker identity or traces: %+v %+v", other.GatewayContext, other.SanitizedTraces)
	}

	if _, err := st.ReadAXObservation(context.Background(), pb, "AX-F9999"); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("missing id must be not found, got %v", err)
	}
	if _, err := st.ReadAXObservation(context.Background(), engine.Principal{}, id); !errors.Is(err, engine.ErrDenied) {
		t.Fatalf("anonymous principal must be denied, got %v", err)
	}
}

package gateway

import (
	"fmt"
	"sync"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

// ProtocolVersion is independent of the application release. Dynamic
// capabilities use existing action/operation/arguments fields, never new tools.
const ProtocolVersion = "1.0"

var silentCatalog = sync.OnceValue(func() string { return mcp.ToolCatalogHash(NewMCPForClient(nil, nil, false).Tools()) })
var confirmCatalog = sync.OnceValue(func() string { return mcp.ToolCatalogHash(NewMCPForClient(nil, nil, true).Tools()) })

func ProtocolCatalogHash(confirm bool) string {
	if confirm {
		return confirmCatalog()
	}
	return silentCatalog()
}

type ProtocolStatus struct {
	ProductVersion      string `json:"product_version"`
	ProtocolVersion     string `json:"protocol_version"`
	ExpectedCatalogHash string `json:"expected_catalog_hash"`
	ObservedCatalogHash string `json:"observed_catalog_hash,omitempty"`
	CatalogState        string `json:"catalog_state"`
	ToolsListedAt       int64  `json:"tools_listed_at,omitempty"`
}

func protocolStatus(s *engine.Store, actor string, confirm bool) ProtocolStatus {
	o := s.MCP.Get(actor)
	v := ProtocolStatus{ProductVersion: engine.Version, ProtocolVersion: ProtocolVersion, ExpectedCatalogHash: ProtocolCatalogHash(confirm), ObservedCatalogHash: o.CatalogHash, ToolsListedAt: o.ToolsListedAt, CatalogState: "unobserved"}
	if o.CatalogHash != "" {
		v.CatalogState = "bridge_mismatch"
		if o.CatalogHash == v.ExpectedCatalogHash {
			v.CatalogState = "bridge_match"
		}
	}
	return v
}

func protocolReply(s *engine.Store, p engine.Principal) ToolReply {
	v := protocolStatus(s, p.Name, p.Grants.ConfirmBeforeExec)
	return ToolReply{Text: fmt.Sprintf("Protocol %s | product %s | catalog %s | %s (bridge evidence only; host cache not observable).", v.ProtocolVersion, v.ProductVersion, v.ExpectedCatalogHash, v.CatalogState), Structured: map[string]any{"protocol": v}}
}

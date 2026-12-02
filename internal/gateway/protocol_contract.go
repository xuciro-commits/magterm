package gateway

import (
	"fmt"
	"sync"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

const ProtocolVersion = "1.0"

var catalogHash = sync.OnceValue(func() string { return mcp.ToolCatalogHash(NewMCP(nil).Tools()) })

func ProtocolCatalogHash() string { return catalogHash() }

type ProtocolStatus struct {
	ProductVersion      string `json:"product_version"`
	ProtocolVersion     string `json:"protocol_version"`
	ExpectedCatalogHash string `json:"expected_catalog_hash"`
	ObservedCatalogHash string `json:"observed_catalog_hash,omitempty"`
	CatalogState        string `json:"catalog_state"`
	ToolsListedAt       int64  `json:"tools_listed_at,omitempty"`
}

func expectedCatalogHashForActor(s *engine.Store, actor string) string {
	if s != nil && actor != "" && actor != "local-admin" {
		if clients, err := s.Clients(engine.Admin); err == nil {
			for _, c := range clients {
				if c.Name == actor && !c.Revoked {
					wall := BuildWallSignboard(s, engine.Principal{Name: c.Name, Workspace: c.Workspace, Grants: c.Grants})
					if wall != "" {
						return mcp.ToolCatalogHash(NewMCPWithWall(nil, nil, wall).Tools())
					}
					break
				}
			}
		}
	}
	return ProtocolCatalogHash()
}

func protocolStatus(s *engine.Store, actor string) ProtocolStatus {
	o := s.MCP.Get(actor)
	v := ProtocolStatus{ProductVersion: engine.Version, ProtocolVersion: ProtocolVersion, ExpectedCatalogHash: expectedCatalogHashForActor(s, actor), ObservedCatalogHash: o.CatalogHash, ToolsListedAt: o.ToolsListedAt, CatalogState: "unobserved"}
	if o.CatalogHash != "" {
		v.CatalogState = "bridge_mismatch"
		if o.CatalogHash == v.ExpectedCatalogHash {
			v.CatalogState = "bridge_match"
		}
	}
	return v
}

func protocolReply(s *engine.Store, p engine.Principal) ToolReply {
	v := protocolStatus(s, p.Name)
	return ToolReply{Text: fmt.Sprintf("Protocol %s | product %s | catalog %s | %s", v.ProtocolVersion, v.ProductVersion, v.ExpectedCatalogHash, v.CatalogState), Structured: map[string]any{"protocol": v}}
}

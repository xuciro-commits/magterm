package gateway

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

const ProtocolVersion = "1.0"

var catalogHash = sync.OnceValue(func() string { return mcp.ToolCatalogHash(NewMCP(nil).Tools()) })

func ProtocolCatalogHash() string { return catalogHash() }

func PrimitiveSchemaHash() string { return ProtocolCatalogHash() }

var discoveryContractHash = sync.OnceValue(func() string {
	help := make([][4]string, 0, len(catalogHelp))
	for _, h := range catalogHelp {
		help = append(help, [4]string{h.key, h.title, h.terms, h.example})
	}
	slices.SortFunc(help, func(a, b [4]string) int { return strings.Compare(a[0], b[0]) })
	caps := slices.Clone(capabilityCatalog)
	slices.SortFunc(caps, func(a, b CapabilityDescriptor) int { return strings.Compare(a.ID, b.ID) })
	ops := append(append(collabContracts(), ownerContracts()...), catalogContracts()...)
	ops = append(ops, nodeContracts()...)
	for _, op := range memoOperations {
		ops = append(ops, operationContract{Key: op.help.key, ReadOnly: op.readOnly, Schema: op.schema, Route: "memo_ingress"})
	}
	slices.SortFunc(ops, func(a, b operationContract) int { return strings.Compare(a.Key, b.Key) })
	raw, err := json.Marshal(struct {
		Help         [][4]string
		Capabilities []CapabilityDescriptor
		Operations   []operationContract
	}{help, caps, ops})
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
})

func DiscoveryContractHash() string { return discoveryContractHash() }

type ProtocolStatus struct {
	ProductVersion      string `json:"product_version"`
	DaemonVersion       string `json:"daemon_version"`
	PrimitiveSchemaHash string `json:"primitive_schema_hash"`
	DynamicCatalogHash  string `json:"dynamic_catalog_hash"`
	HostSchemaState     string `json:"host_schema_state"`
	ProtocolVersion     string `json:"protocol_version"`
	ExpectedCatalogHash string `json:"expected_catalog_hash"`
	ObservedCatalogHash string `json:"observed_catalog_hash,omitempty"`
	CatalogState        string `json:"catalog_state"`
	ToolsListedAt       int64  `json:"tools_listed_at,omitempty"`
}

func expectedCatalogHashForActor(_ *engine.Store, _ string) string {
	return ProtocolCatalogHash()
}

func protocolStatus(s *engine.Store, actor string) ProtocolStatus {
	o := s.MCP.Get(actor)
	v := ProtocolStatus{ProductVersion: engine.Version, DaemonVersion: engine.Version, PrimitiveSchemaHash: PrimitiveSchemaHash(), DynamicCatalogHash: DiscoveryContractHash(), HostSchemaState: "unobserved", ProtocolVersion: ProtocolVersion, ExpectedCatalogHash: expectedCatalogHashForActor(s, actor), ObservedCatalogHash: o.CatalogHash, ToolsListedAt: o.ToolsListedAt, CatalogState: "unobserved"}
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
	return ToolReply{Text: fmt.Sprintf("Protocol %s | daemon %s | primitive schema %s | dynamic discovery definitions %s | bridge %s | host schema unobserved", v.ProtocolVersion, v.DaemonVersion, v.PrimitiveSchemaHash, v.DynamicCatalogHash, v.CatalogState), Structured: map[string]any{"protocol": v}}
}

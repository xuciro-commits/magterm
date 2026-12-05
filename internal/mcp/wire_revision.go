package mcp

import (
	"encoding/json"
	"fmt"
)

const (
	modernProtocolVersion     = "2026-07-28"
	protocolVersionMetaKey    = "io.modelcontextprotocol/protocolVersion"
	clientInfoMetaKey         = "io.modelcontextprotocol/clientInfo"
	clientCapabilitiesMetaKey = "io.modelcontextprotocol/clientCapabilities"
	serverInfoMetaKey         = "io.modelcontextprotocol/serverInfo"
)

func requestProtocolVersion(raw json.RawMessage) string {
	var p ParamsBase
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	v, _ := p.Meta[protocolVersionMetaKey].(string)
	return v
}

// Modern HTTP is stateless: classification must be local to this request.
// A connected stdio peer that completed discovery may omit its envelope
// for compatibility with earlier Magterm clients.
func (s *Server) modernRequest(ss *ServerSession, msg rpcMessage) bool {
	if msg.Method == "server/discover" {
		if ss != nil && ss.conn != nil {
			ss.modernDiscovered.Store(true)
		}
		return true
	}
	if msg.Method == "initialize" {
		if ss != nil {
			ss.modernDiscovered.Store(false)
		}
		return false
	}
	if rev := requestProtocolVersion(msg.Params); rev != "" {
		return rev == modernProtocolVersion
	}
	if ss == nil {
		return false
	}
	if ss.httpVersion != "" {
		return ss.httpVersion == modernProtocolVersion
	}
	return ss.conn != nil && ss.modernDiscovered.Load()
}

func modernRequestParams(raw json.RawMessage, impl *Implementation) (json.RawMessage, error) {
	var p map[string]json.RawMessage
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if p == nil {
		p = map[string]json.RawMessage{}
	}
	meta := map[string]json.RawMessage{}
	if b := p["_meta"]; len(b) > 0 && string(b) != "null" {
		if err := json.Unmarshal(b, &meta); err != nil {
			return nil, err
		}
	}
	meta[protocolVersionMetaKey] = json.RawMessage(`"2026-07-28"`)
	info, err := json.Marshal(impl)
	if err != nil {
		return nil, err
	}
	meta[clientInfoMetaKey] = info
	if _, ok := meta[clientCapabilitiesMetaKey]; !ok {
		meta[clientCapabilitiesMetaKey] = json.RawMessage("{}")
	}
	p["_meta"], err = json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	return json.Marshal(p)
}

func requestPrincipalName(method string, raw json.RawMessage) string {
	var p struct {
		Name   string `json:"name"`
		URI    string `json:"uri"`
		TaskID string `json:"taskId"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	switch method {
	case "tools/call", "prompts/get":
		return p.Name
	case "resources/read":
		return p.URI
	case "tasks/get", "tasks/update", "tasks/cancel":
		return p.TaskID
	}
	return ""
}

// Stamp only modern successful JSON-RPC results, at the wire boundary after
// middleware. Preserve extension discriminators and authored metadata.
// No handler-specific copies and no global HTTP negotiation state.
func (s *Server) modernResult(method string, raw json.RawMessage) (json.RawMessage, error) {
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("MCP result must be an object: %w", err)
	}
	if out == nil {
		out = map[string]json.RawMessage{}
	}
	if len(out["resultType"]) == 0 {
		out["resultType"] = json.RawMessage(`"complete"`)
	}
	meta := map[string]json.RawMessage{}
	if b := out["_meta"]; len(b) > 0 && string(b) != "null" {
		if err := json.Unmarshal(b, &meta); err != nil {
			return nil, err
		}
	}
	if _, ok := meta[serverInfoMetaKey]; !ok {
		b, e := json.Marshal(s.impl)
		if e != nil {
			return nil, e
		}
		meta[serverInfoMetaKey] = b
	}
	var err error
	out["_meta"], err = json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	switch method {
	case "server/discover", "tools/list", "prompts/list", "resources/list", "resources/templates/list", "resources/read":
		if len(out["ttlMs"]) == 0 {
			out["ttlMs"] = json.RawMessage("0")
		}
		if len(out["cacheScope"]) == 0 || string(out["cacheScope"]) == `""` {
			out["cacheScope"] = json.RawMessage(`"private"`)
		}
	}
	// Retain the old top-level serverInfo in discovery for already deployed
	// Magterm clients; modern clients use the final-spec metadata.
	return json.Marshal(out)
}

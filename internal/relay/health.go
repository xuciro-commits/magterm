package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type HealthView struct {
	Address      string `json:"address"`
	Online       bool   `json:"online"`
	State        string `json:"state"`
	LatencyMs    int64  `json:"latency_ms"`
	Version      string `json:"version,omitempty"`
	OnlineAgents int    `json:"online_agents"`
	MCPIngresses int    `json:"mcp_ingresses,omitempty"`
	Message      string `json:"message,omitempty"`
}

func ProbeHealth(ctx context.Context, rawAddr string) HealthView {
	addr := strings.TrimSpace(rawAddr)
	if addr == "" {
		return HealthView{State: "unconfigured", Message: "尚未配置公网中继"}
	}
	norm, err := ValidateAddress(addr)
	if err != nil {
		return HealthView{Address: addr, State: "error", Message: err.Error()}
	}
	client, base, err := HTTPClient(norm, 5*time.Second)
	if err != nil {
		return HealthView{Address: norm, State: "error", Message: err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
	if err != nil {
		return HealthView{Address: norm, State: "error", Message: err.Error()}
	}
	t0 := time.Now()
	resp, err := client.Do(req)
	rtt := time.Since(t0).Milliseconds()
	if err != nil {
		return HealthView{Address: norm, State: "offline", LatencyMs: rtt, Message: "中继不可达: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return HealthView{Address: norm, State: "error", LatencyMs: rtt, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	var payload struct {
		Status       string `json:"status"`
		Version      string `json:"version"`
		OnlineAgents int    `json:"online_agents"`
		MCPIngresses int    `json:"mcp_ingresses"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	return HealthView{
		Address:      norm,
		Online:       true,
		State:        "online",
		LatencyMs:    rtt,
		Version:      payload.Version,
		OnlineAgents: payload.OnlineAgents,
		MCPIngresses: payload.MCPIngresses,
		Message:      fmt.Sprintf("在线 · %dms", rtt),
	}
}

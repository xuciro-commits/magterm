package gateway

import (
	"context"
	"fmt"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

type nodeOperation struct {
	action string
	help   operationSpec
	run    func(context.Context, *engine.Store, engine.Principal, NodesArgs) (ToolReply, error)
}

var nodeOperations []nodeOperation

func buildNodeOperations() []nodeOperation {
	return []nodeOperation{
		{action: "discover", help: operationSpec{"node.discover", "Inspect execution scope and capabilities / 查询授权执行范围与能力", "discover capability availability scope workspace allowed_roots allowed_nodes default_cwd execution_scope 节点 能力 发现 授权范围 权限范围 工作区 允许目录 获准目录 可用目录 可访问目录 可执行目录 哪些目录 目录范围 执行目录 默认目录", `nodes(action="discover") — returns execution_scope (allowed_nodes, allowed_roots, default_cwd); target node may be specified. catalog/search is the short path for ordinary tool discovery.`}, run: runNodeDiscover},
		{action: "describe", help: operationSpec{"node.describe", "Inspect a capability / 查看能力详情", "describe capability schema 详情 能力 参数", `nodes(action="describe",node="NODE",capability="CAPABILITY",operation="OP") — live downstream schema where applicable.`}, run: runNodeDescribe},

		{action: "protocol", help: operationSpec{"node.protocol", "Inspect protocol / 查询协议", "protocol schema hash 版本 协议", `nodes(action="protocol")`}, run: runNodeProtocol},
		{action: "skills/list", help: operationSpec{"skills.list", "List skills / 查询技能", "skill workflow list 技能 工作流", `nodes(action="skills/list")`}, run: runSkillList},
		{action: "skills/get", help: operationSpec{"skills.get", "Get skill metadata / 技能详情", "skill metadata get 技能 详情", `nodes(action="skills/get",uri="SKILL_URI")`}, run: runSkillGet},
		{action: "skills/read", help: operationSpec{"skills.read", "Read a skill / 读取技能", "skill read resource 技能 读取", `nodes(action="skills/read",uri="SKILL_URI")`}, run: runSkillRead},
		{action: "mcp/list", help: operationSpec{"mcp.list", "List shared servers / 查询共享 MCP", "mcp list server 工具 服务", `nodes(action="mcp/list")`}, run: runMCPList},
		{action: "mcp/tools", help: operationSpec{"mcp.tools", "List server tools / 查看服务工具", "mcp tools list tool 工具 列表", `nodes(action="mcp/tools",capability="SERVER_ID")`}, run: runMCPTools},
		{action: "mcp/describe", help: operationSpec{"mcp.describe", "Read tool schema / 查看工具参数", "mcp describe schema 参数 工具", `nodes(action="mcp/describe",capability="SERVER_ID",operation="TOOL")`}, run: runMCPDescribe},
	}
}
func nodeOperationByAction(action string) (nodeOperation, bool) {
	for _, op := range nodeOperations {
		if op.action == action {
			return op, true
		}
	}
	return nodeOperation{}, false
}
func dispatchNodeOperation(ctx context.Context, s *engine.Store, p engine.Principal, v NodesArgs) (ToolReply, error) {
	op, ok := nodeOperationByAction(v.Action)
	if !ok {
		return ToolReply{}, engine.WithEffect(fmt.Errorf("unknown nodes action %q", v.Action), engine.EffectNone)
	}
	return op.run(ctx, s, p, v)
}
func runNodeProtocol(ctx context.Context, s *engine.Store, p engine.Principal, v NodesArgs) (ToolReply, error) {
	return protocolReply(s, p), nil
}
func nodeHelpEntries() []operationSpec {
	out := make([]operationSpec, 0, len(nodeOperations))
	for _, op := range nodeOperations {
		out = append(out, op.help)
	}
	return out
}
func nodeContracts() []operationContract {
	schema := mcp.InputSchemaFor[NodesArgs]()
	out := make([]operationContract, 0, len(nodeOperations))
	for _, op := range nodeOperations {
		out = append(out, operationContract{Key: op.help.key, ReadOnly: true, Schema: schema, Route: "nodes:" + op.action})
	}
	return out
}

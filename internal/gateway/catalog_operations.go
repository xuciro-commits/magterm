package gateway

import (
	"context"
	"strings"

	"magterm/internal/engine"
	"magterm/internal/mcp"
)

type catalogOperation struct {
	help   operationSpec
	schema map[string]any
	run    func(context.Context, *engine.Store, engine.Principal, catalogRequest) (ToolReply, error)
}

var catalogOperations []catalogOperation

func buildCatalogOperations() []catalogOperation {
	schema := mcp.InputSchemaFor[catalogRequest]()
	return []catalogOperation{
		{help: operationSpec{"catalog.search", "Find tools / 搜索能力", "search find tools capability discover 搜索 能力 复用项目能力 发现已有资产 查找已沉淀工作流 reuse existing capability", `nodes(action="search",query="...") — use node=NODE for device-specific readiness; kind="asset" for authorized project assets. Inspect only relevant results; no automatic execution.`}, schema: schema, run: catalogSearch},
		{help: operationSpec{"catalog.inspect", "Inspect a result / 查看精确能力", "inspect schema detail 工具 参数 详情", `nodes(action="inspect",id="RESULT_ID")`}, schema: schema, run: catalogInspect},
	}
}
func catalogOperationByName(name string) (catalogOperation, bool) {
	for _, op := range catalogOperations {
		if strings.TrimPrefix(op.help.key, "catalog.") == name {
			return op, true
		}
	}
	return catalogOperation{}, false
}
func catalogHelpEntries() []operationSpec {
	out := make([]operationSpec, 0, len(catalogOperations))
	for _, op := range catalogOperations {
		out = append(out, op.help)
	}
	return out
}
func catalogContracts() []operationContract {
	out := make([]operationContract, 0, len(catalogOperations))
	for _, op := range catalogOperations {
		out = append(out, operationContract{Key: op.help.key, ReadOnly: true, Schema: op.schema, Route: "nodes_or_exec_catalog"})
	}
	return out
}

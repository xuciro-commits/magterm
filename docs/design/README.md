# Magterm 产品设计与系统架构契约

本目录是 Magterm 从 `v0.8.3` 迈向 `v1.0` 的**唯一权威设计与工程契约（Single Source of Truth）**。人类维护者与多个协作智能体（Gemini、ChatGPT、Claude、Codex 等）在并行演进代码时，以本目录定义的领域概念、交互铁律、协议边界与验收标准为准，不在单一模块中私自发明平行概念。

## 文档矩阵与阅读路径

每一篇文档只聚焦一个正交切面，保持精炼、可核查、直接映射代码事实：

| 编号 | 文档 | 解决的核心问题 | 关键源码映射 |
| :--- | :--- | :--- | :--- |
| **01** | [产品灵魂与第一性边界](01-vision-and-boundaries.md) | Magterm 是什么、与 Magpie 如何对偶、为什么本机只是普通节点、哪十件事绝不做 | `cmd/magterm/`、`internal/engine/nodes.go` |
| **02** | [双层领域模型与三视图折叠](02-domain-model-and-views.md) | 内核 6 个正交实体如何支撑复杂授权，同时在界面上折叠为傻瓜友好的 3 大主视图 | `internal/engine/store.go`、`internal/gateway/web/` |
| **03** | [零心智接入、热生效矩阵与双路兜底](03-zero-friction-onboarding.md) | 如何做到“一键全开静默即用 + 行内礼貌重启”，同时提供手动兜底与字节级无损卸载 | `internal/gateway/local_clients.go`、`agent_restart_wiring.go`、`internal/tcc/` |
| **04** | [统一资源体系、五原语与按需代理](04-unified-resources-and-protocol.md) | 如何在死守 5 个底层原语的前提下，承载多模态、标准 Skills 与防上下文爆炸的通用 MCP 代理 | `internal/gateway/tools.go`、`skills.go`、`result_content.go`、`internal/capability/` |
| **05** | [诚实安全边界与四层真实观测](05-security-and-evidence-chain.md) | 6 道独立权限闸门如何判定、为何不把代理开关伪装成 OS 沙箱、连接证据如何分四层实证 | `internal/engine/mcp_observation.go`、`connection_events.go`、`capabilities.go` |
| **06** | [演进路线图与真机验收契约](06-roadmap-and-acceptance.md) | `v0.8.3 → v0.9 → v1.0` 的模块拆解、多智能体防踩踏规则与真机端到端验收红线 | `Makefile`、`scripts/smoke.mjs`、`AGENTS.md` |

英文简版边界摘要保留于 [`../product-architecture.md`](../product-architecture.md)，供跨工具快速检索；若摘要与本目录分册细节存在差异，以本目录分册为准。

## 契约维护守则（借鉴 Magpie Subsystems 规范）

1. **严格区分“已落地事实”与“目标契约”**：每篇文档均明确标注 `v0.8.3 当前基线` 与 `v0.9–v1.0 目标契约`。尚未通过真机端到端验证的能力，绝不在文档或 UI 中表述为“已支持”。
2. **代码与契约同提交演进**：当一次提交改变了对象关系、默认值、状态迁移、权限边界或失败降级行为时，必须在同一提交（或紧随其后的文档提交）中更新对应分册；纯内部重构无需改动文档。
3. **只链接符号，不粘贴易腐代码**：文档通过包路径、表名与核心函数名锚定实现，解释函数签名本身无法表达的业务不变量与踩坑教训（如 `25s` 客户端硬超时、`cdhash` 签名失忆、SwiftData 归档缓存）。

# Magterm 个人版 · 研发路线

main 只承接个人版；企业 Fabric、独立 Endpoint、临时协助租约及企业资源治理不在本仓库规划。产品边界见 [设计](design.md)，跨节点接入见 [网关路由](gateway-routing.md)。

| 能力 | 验收原则 |
| --- | --- |
| 五原语 Protocol 1.0 | 目录稳定、真实退出码、字节、任务续读 |
| Local / SSH / Reliable SSH / 远端网关 | 免装优先；无法直连使用已有转发路径；不重放未知执行 |
| 客户端接入 | 一键配置、撤销、冲突保护、真实连接证据 |
| 资源库 | MCP / Skills / Programs；按需发现与调用 |
| 内置浏览器与桌面能力 | Agent Browser / Cua Driver；上游运行时、版本检查、真实操作证据 |
| 更新与发布 | 轻量、可回退、签名连续性、实际宿主验收 |

近期：内置 Agent Browser 与 Skill；验证真实 AI 客户端发现路径；按需完善现有远端网关路由、资源发现和启动体验。不增加组织治理或浏览器身份库。

日常定点测试，风险变化才扩大。正式发布按 [发布规则](releases/README.md)，升级遵循 [在线升级](online-upgrade.md)。证据绑定候选和环境，不把规划当已实现。

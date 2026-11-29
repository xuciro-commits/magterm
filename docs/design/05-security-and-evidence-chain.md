# 05 · 诚实安全边界与四层真实观测

> **安全与观测铁律**：**安全上绝不欺骗管理员（严格区分网关协议层授权与操作系统真实权限边界），观测上绝不欺骗用户（严格区分配置文件写入、协议握手、鉴权调用与宿主真实渲染）。**

## 1. 请求裁决链路：六道正交权限闸门

任何智能体发起的一次执行、能力调用或资源读取请求，在触达目标节点前必须依次通过网关的 **6 道独立闸门**（[`internal/engine/store.go`](../../internal/engine/store.go)、[`capabilities.go`](../../internal/engine/capabilities.go)、[`gateway/http.go`](../../internal/gateway/http.go)），任一闸门拒绝立即中止并写入审计表（`audit`）：

| 闸门序号 | 裁决维度 | 权威状态源 | 拒绝行为与边界 |
| :--- | :--- | :--- | :--- |
| **Gate 1 · 身份与吊销** | 调用方凭证是否有效且未吊销 | `clients.digest`、`revoked=0`（或本地命名桥接身份） | 吊销后毫秒级失效，所有在途续读与新请求统一返回 `ErrDenied` |
| **Gate 2 · 入口平面隔离** | 请求来自本机回环还是公网/隧道 | 控制面 `127.0.0.1:18780` vs 受限入口 `127.0.0.1:18781/mcp` | `18781` 端口硬编码拒绝管理员令牌，且仅放行显式开启 `allow_remote_ingress=true` 的 `mt_` 客户端令牌 |
| **Gate 3 · 节点路由范围** | 是否获准触达目标 `node` | `client_grants.allowed_nodes`（支持 `["*"]` 或精确节点名数组） | 未在白名单内的节点既不可执行 `exec/session`，也不会在 `nodes` 发现结果中泄露 |
| **Gate 4 · 目录与程序策略** | 工作目录边界与是否允许完整 Shell | `workspaces.root`、`workspaces.shell`、`workspaces.programs` | 当 `shell=0` 时，禁止 `$SHELL -lc` 任意命令解释，仅允许直接以 `argv` 启动白名单程序且校验路径不越出 `root` |
| **Gate 5 · 交互终端与宿主确认提示** | 是否允许伪终端及宿主前置弹窗建议 | `client_grants.allow_pty`、`confirm_before_exec` | `allow_pty=0` 强制阻断 `session(open)` 与 `exec(pty=true)`；`confirm_before_exec` 控制暴露给宿主的 `destructiveHint` 注解 |
| **Gate 6 · 高阶代理与技能独立授权** | 是否获准调用受管 MCP 代理或读取指定 Skill | `capability_bindings`、`capability_grants`、`skill_grants` | 要求**节点级已启用**且**当前 Agent 已单独授权**双重满足；每次 `resources/read` 与代理调用均实时回表重验，不信缓存 |

## 2. 操作系统权威等价原则：为什么不把代理开关伪装成沙箱？

许多工具网关常犯一个危险的认知误导：给用户提供一个“禁用某工具”的开关，却隐瞒了智能体仍拥有宿主机完整 Bash 权限的事实。Magterm 在架构文档与界面提示中坚持**彻底诚实**：

1. **代理开关管的是“高阶结构化通道”，不是 OS 内核隔离**：
   当某个 Agent 在 `local` 节点拥有 `workspaces.shell = 1`（完整原生登录 Shell）时，关闭它的 `cua-driver` 桌面代理授权，仅阻止它通过 `exec(capability="cua-driver", ...)` 使用网关托管的后台结构化 MCP 通道；由于它本身就是当前登录用户的进程权限，理论上仍可在 Shell 中直接调用已安装的二进制命令。
2. **需要真正强隔离时的正确路径**：
   若接入的是不可信的外部远端 Agent，管理员不应依赖单个能力开关，而应组合使用：**① 独立受限 `Workspace`（设置 `shell = 0` + 严格 `programs` 白名单，如仅允许 `git`）**，或 **② 将该节点指向使用低权限专用 Linux/macOS 系统账户登录的 SSH 目标**。终端访问权在物理上永远等价于其底层操作系统的真实账户权限。
3. **凭证永不下发给智能体（Brokered Credentials）**：
   节点的 SSH 私钥、`ControlMaster` 套接字、隧道密钥以及未来下游 HTTP MCP 的 `Bearer / OAuth` 凭证全部只驻留在网关侧或宿主机 SSH Agent 中；智能体上下文里永远只持有可随时吊销的客户端身份，无法提取底层基础设施私钥。

## 3. 四层真实观测与证据链（拒绝“假绿灯”）

在多宿主生态中，“把配置写进了 JSON 文件”与“模型真的收到了截图像素”之间隔着四道鸿沟。Magterm 通过 [`internal/engine/mcp_observation.go`](../../internal/engine/mcp_observation.go)、SSE 实时流 [`connection_events.go`](../../internal/gateway/connection_events.go) 与兼容性报告表（`compatibility_reports`）建立四级严格递进的真实证据链：

| 证据层级 | 状态名称 | 精确判定依据（代码事实源） | 绝不越级推断的边界 |
| :--- | :--- | :--- | :--- |
| **L1 · 配置落盘** | `Wired` / `AppBehind` | `wiring-state.json` 摘要匹配外部配置文件/SwiftData 库；若宿主进程启动早于 `ChangedAt` 则标记 `RestartNeeded` | **落盘不等于在线**：宿主未启动或未重启前，绝不标绿灯“已连接” |
| **L2 · 协议握手** | `Discovered` / `Initialized` | `MCPObservations` 真实捕获到该客户端身份的 `server/discover`、`initialize` 或 `tools/list` 请求，并经 SSE 推送到前端 | **握手不等于活跃**：当控制面 SSE 流断开时，前端立即将状态降级标记为 `已过期（Stale）` |
| **L3 · 鉴权调用** | `Active` / `Gateway Delivered` | 记录 `LastCallAt`（MCP 工具层完成）与 `LastGatewayCallAt`（引擎实际执行完成）、调用计数 `Calls` 及错误计数 `ToolErrors` | **引擎执行完成不等于上游收到**：区分进程跑完与 MCP 响应帧成功写回客户端管道 |
| **L4 · 载荷与宿主兼容实证** | `Payload Prepared` vs `Client Verified` | `RecordPayload` 仅统计网关按标准构造并发出的 `image / audio / resource / json` 次数；真实渲染结果独立存于 `compatibility_reports` | **发出标准帧不等于模型看见**：例如 `v0.8.1` 真机实测中，ChatGPT 成功消费 `ImageContent`，而某版本 Gemini Mac 客户端虽在 stdio 收到标准 `ImageContent` 却只向模型透传了文本——此类差异必须如实呈现为宿主兼容性事实 |

### macOS 系统级权限原生直读（[`internal/tcc`](../../internal/tcc)）
针对桌面自动化依赖的 macOS 隐私权限，网关不靠猜、也不弹骚扰脚本，而是通过 `purego` 直接绑定系统 `ApplicationServices`（`AXIsProcessTrusted`）与 `CoreGraphics`（`CGPreflightScreenCaptureAccess`）实时读取当前二进制的真实授权状态，并在未授权时提供一键跳转系统设置对应隐私面板的精确入口。

## 4. 行业标杆设计参考与取舍

| 参考对象 | 吸收的安全与观测范式 | Magterm 的落地实践 |
| :--- | :--- | :--- |
| **[HashiCorp Boundary](https://www.hashicorp.com/en/blog/secure-mainframe-access-with-hashicorp-boundary)** | **凭证代填（Credential Brokering）**：操作者按身份连接网关，网关代为向目标注入 SSH 凭证并集中留存会话审计，客户端永不接触长效密钥 | 智能体仅凭 `mt_` 令牌或本机受控 stdio 接入，SSH 密钥与连接池完全封装在网关内，配合 `audit` 与 `iolog` 留存完整操作轨迹 |
| **[Teleport Agentic Identity Framework](https://goteleport.com/docs/agentic-identity-framework/)** | 将每个 AI Agent 视为拥有独立身份、独立最小权限集与独立审计流的一等主体，杜绝所有 Agent 共用一把静态万能钥匙 | 每个接入宿主（`gemini`、`claude-code`、`codex`、远端隧道）均分配独立 `Principal`、独立 `client_grants` 与独立 `MCPObservation` 观测桶 |
| **Apple macOS TCC 透明授权体系** | 基于签名身份的显式系统级隐私边界 | 网关能力授权与 macOS TCC 系统授权双层解耦展示，缺哪一层就如实指出哪一层，绝不混为一谈 |

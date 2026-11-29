# 01 · 产品灵魂与第一性边界

> **一句话定义**：Magterm 是 AI 智能体与真实计算环境之间的**通用执行资源网关（Universal Agent Execution Gateway）**——让任何获得授权的智能体，无需关心底层传输与环境差异，像操作本机一样安全、透明、连续地调度任意真实计算节点上的 Shell、桌面与能力资源。

## 1. 产业坐标：与 Magpie 的双生对偶拓扑

如果把智能体完成现实世界工程任务的链路拆解为“大脑思考”与“手脚执行”两半，Magterm 与同门的 **Magpie** 恰好构成了完全对称的基础设施拓扑：

| 维度 | Magpie（推理资源网关） | Magterm（执行资源网关） |
| :--- | :--- | :--- |
| **上游消费者** | Claude Code、Codex、Cursor、Gemini 等宿主 | ChatGPT、Gemini、Claude、Codex、Cursor 等宿主 |
| **交换的核心资源** | 模型算力、API Key / 订阅账号、Token 预算、推理路由 | 真实计算节点、POSIX Shell / PTY、桌面 GUI、MCP 与 Skills |
| **屏蔽的底层复杂度** | 多厂商协议差异、限流故障转移、客户端配置注入 | 跨机免装 SSH 复用、断线保活续传、权限边界、多模态与能力代理 |
| **部署哲学** | 零外部运行时依赖、纯本地优先单二进制 | 零外部运行时依赖、`CGO_ENABLED=0` 纯 Go 单二进制（`~21 MB`） |

在这套分工中：
- **模型**提供推理智能；
- **Agent 宿主**持有对话上下文、任务规划与工具选择权；
- **Magterm** 负责身份接入、能力发现、权限裁决、会话保持与跨机路由；
- **计算节点（Node）** 提供真实的 CPU、文件系统、登录环境、已安装程序与图形桌面。

## 2. 三大第一性架构法则

### 法则一：Agent 与计算节点彻底解耦
ChatGPT 不需要知道如何维护一条抗闪断的 OpenSSH `ControlMaster` 长连接；Gemini 不需要关心客户端 `25s` 工具调用硬超时如何切分长任务；Claude 也不需要知道某个项目依赖的数据库 CLI 或 [Cua Driver](https://cua.ai/cua-driver) 究竟装在本机 MacBook 还是机房的 Linux / Mac mini 服务器上。连接生命周期、流控分段、凭证代填与协议转换全部由 Magterm 吸收。

### 法则二：本机平权（`local` 只是零网络跳转的一台普通节点）
在绝大多数本地工具里，“本机”拥有硬编码的特殊地位，远程机器则是事后打补丁的二等公民。Magterm 从内核层（[`internal/engine/nodes.go`](../../internal/engine/nodes.go)）彻底抹平了这一特权：
- `local` 与 `macserver`（SSH）、`gpu-box`（Reliable SSH）共享完全一致的节点契约、工作目录作用域、能力绑定表（`capability_bindings`）与按客户端授权模型（`client_grants`）。
- 网关控制面恰好运行在本机，不代表接入网关的智能体天然拥有本机执行权；控制面管理权限（`127.0.0.1:18780` 管理员令牌）与数据面执行权限（`mt_` 客户端令牌）严格分离。

### 法则三：尊重真实操作系统语义，绝不重造“玩具沙箱 OS”
智能体在大规模预训练中已经精通标准 POSIX Shell、Unix 管道、退出码与常见开发工具链。Magterm 拒绝像部分编码沙箱那样发明几十个 `read_file_lines`、`git_commit_wrapper` 之类的残缺包装器，而是原汁原味保留：
- 用户真实的登录环境（`$SHELL -lc` 注入完整 `PATH`、Homebrew / Nix / 语言工具链，见 [`internal/engine/login_env.go`](../../internal/engine/login_env.go)）；
- 严格分离的 `stdout` / `stderr` 字节流、原始二进制无损读写（Base64 帧）与真实进程退出码 / 信号（`SIGINT`、`SIGTERM`、`SIGKILL`）；
- 真正的跨轮次 POSIX 伪终端（PTY）与远端免预装执行——只要本机能 SSH 登录目标机器，远端无需预装任何守护进程或配置节点密钥即可纳管。

## 3. 严苛的“十不准”边界清单（What Magterm Never Does）

产品的锋利度取决于它拒绝做什么。Magterm 永远不越过以下十条红线：

1. **不做模型推理与提示词网关**：不转发 LLM API 请求，不统计模型 Token 账单，不篡改宿主的系统身份提示词（推理路由交给 Magpie 或宿主自身）。
2. **不做对话宿主或聊天壳**：不内置聊天窗口，不存储用户的对话上下文历史。
3. **不捆绑重量级容器运行时**：绝不要求用户安装 Docker Desktop、Podman、Kubernetes 或虚拟机才能启动网关；双击 `/Applications/Magterm.app` 即完成全部交付。
4. **不在远端服务器强装常驻 Agent**：`ssh` 模式零远端落盘；`reliable_ssh` 模式仅在远端 `~/.cache/magterm-remote/<id>/` 按需拉起零依赖 POSIX 脚本组支撑断网保活，任务结束后不留系统级服务污染。
5. **不膨胀底层工具原语**：无论未来接入多少种能力，Magterm 自身暴露的执行原语永远锁定为 `exec / session / io / jobs / nodes` 五项。
6. **不把“远程节点”伪装成“与本机共享同一文件系统”**：诚实暴露目标节点身份（`node` 参数）、路径与系统差异，不做隐式全盘目录同步。
7. **不静默劫持其他软件的私有资产**：不自动扫描并接管用户在宿主内私配的 MCP 或个人目录中的私有 Skills，仅提供用户主动触发的只读导入向导。
8. **不把应用层代理开关谎称为操作系统级沙箱**：诚实告知管理员“若已授予节点完整 Shell 权限，关闭单个 MCP 代理开关并不能阻止 Shell 直接运行二进制”。
9. **不伪造“已连接 / 已支持”的虚假绿灯**：未观测到真实协议握手不标“在线”，未验证客户端渲染图片不标“已实测支持多媒体”。
10. **退出桌面窗口绝不杀死后台网关与运行中任务**：macOS 原生窗口与状态栏（[`cmd/magterm/desktop_darwin.go`](../../cmd/magterm/desktop_darwin.go)）仅是控制面的视图宿主，后台 LaunchAgent 守护进程与活跃长任务独立存活。

## 4. 行业标杆设计参考与取舍

| 参考对象 | 吸收的核心设计精华 | Magterm 的差异化取舍 |
| :--- | :--- | :--- |
| **POSIX / Plan 9 万物皆流哲学** | 用极小正交原语（`exec` + `io` 字节流 + 信号）表达任意复杂计算组合，而非堆砌业务 API | 在经典字节流之上叠加现代 MCP 类型化结果（图片、音频、结构化 JSON）与幂等 `request_id` |
| **OpenSSH `ControlMaster`** | 利用标准 SSH 多路复用将跨机命令延迟从 `~214ms` 压至 `~30ms`，远端零安装（类似 Ansible 免 Agent 思想） | 补齐纯 `ControlMaster` 断网即断流的短板，增加 `reliable_ssh` 远端游标续传层 |
| **[Tailscale Aperture](https://tailscale.com/docs/aperture/what-is-aperture)** | 清晰的智能体身份与基础设施访问解耦，以及团队级 [MCP 连接器](https://tailscale.com/docs/aperture/mcp-server) 与 [Skill 共享](https://tailscale.com/blog/skill-sharing-with-aperture) 视角 | Aperture 聚焦云端 API 与远程 HTTP MCP；Magterm 深耕**本机与多机真实 OS 执行、持久 PTY、免装 SSH 与本地桌面 GUI**，并可在网络层与 Tailscale 无缝互补 |
| **[Docker MCP Gateway](https://github.com/docker/mcp-gateway) / [Stacklok ToolHive](https://github.com/stacklok/toolhive)** | 统一的 MCP 注册表、凭证隔离注入与工具分类治理 | 摒弃其沉重的 Docker/K8s 容器隔离路径——因为智能体恰恰需要触达宿主机真实的 Xcode、Git 工作树、GPU 与桌面应用 |
| **[Dagger Container Use](https://www.augmentcode.com/mcp/container-use) / E2B** | 面向并发编码任务的执行环境隔离思路 | 不把用户锁死在一次性空白容器里，而是直接调度用户长期打磨的真实开发机与服务器集群 |

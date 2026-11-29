# 04 · 统一资源体系、五原语与按需代理

> **协议核心哲学**：**底层原语极度克制（永远只暴露 5 个原生执行原语），上层能力无限生长（全面拥抱标准多模态、SEP-2640 Skills 与自适应按需 MCP 代理）**——既不把网关做成几百个碎工具的大杂烩，也不让下游海量工具 Schema 撑爆模型的上下文窗口。

## 1. 三类资源 × 三层所有权：统一治理不等于统一搬运

Magterm 将计算环境中的一切能力归纳为正交的三大类，并严格区分三层资产所有权：

### 三大资源类型
| 资源类型 | 解决的核心问题 | 权威载体 | 执行权关系 |
| :--- | :--- | :--- | :--- |
| **MCP** | 智能体**可以调用什么结构化能力** | 本地/远端 `stdio` 进程或远程 Streamable `HTTP` 端点 | 走网关代理时受独立授权边管控 |
| **Skills** | 智能体**应该按照什么规范与流程使用能力** | `SKILL.md` 指令文档 + 参考资料/模板清单（SHA-256 校验） | **纯知识指导，零隐式提权** |
| **Programs** | 目标终端上**实际安装了什么原生命令行程序** | 节点 `$PATH` 下的二进制（如 `git`、`go`、`ffmpeg`、`cua-driver`） | 受节点与目录 `shell / programs` 策略管控 |

### 三层所有权边界
1. **Agent 自有层（宿主自治）**：用户在 ChatGPT、Claude 或 Codex 内部私自安装的插件与个人私有 Skills。Magterm **绝不静默扫描或强行合并**它们；仅在资源库提供显式的「从本机已有客户端导入」单向只读向导，用户勾选确认后才复制一份快照进入网关共享层。
2. **网关共享层（Magterm 权威托管）**：跨智能体复用的团队研发规范 Skills（`v0.8.3` 已实现不可变快照库 [`internal/engine/skills.go`](../../internal/engine/skills.go)）与共享外部 MCP 服务（如 GitHub、Linear、Sentry MCP）。一处配置，按权限勾选分发给多个 Agent。
3. **终端与项目自有层（节点原地驻留）**：强绑定特定硬件或仓库路径的能力——例如 `macserver` 上的 `cua-driver`、Linux GPU 机上的推理脚本，或某个 Git 仓库 `.agents/skills/` 下的项目专属技能。**它们继续留在原机器与原仓库中运行**，Magterm 只负责发现索引、权限校验与透明路由，绝不把整台服务器的目录搬回本机。

## 2. 坚如磐石的五个执行原语与防超时流控内核

无论接入多少台机器，Magterm 自身暴露的执行面固定为 [`internal/gateway/tools.go`](../../internal/gateway/tools.go) 中的 **5 个正交原语**：`exec`、`session`、`io`、`jobs`、`nodes`。支撑这 5 个原语在真实桌面宿主中稳定跑通长任务的，是三项关键底层机制：

### 机制一：`15s` 自动平滑让出与游标无损续读（终结 `25s` 硬超时）
主流桌面宿主对单次 MCP 工具 RPC 设有严苛的客户端硬超时（例如 `Gemini.app` 固定 `25s` 报 `CLIENT_TIMEOUT`，远程隧道常见 `30s` 断流）。为此，Magterm 在网关与引擎层（[`execution.go`](../../internal/engine/execution.go)、[`tools.go`](../../internal/gateway/tools.go)）实施确定性时间窗控制：
- **默认平滑让出（`DefaultYieldMs = 15000`）**：未显式传参时，`exec` 与 `session(exec)` 最多等待 `15s`；显式传参最高钳制在 **`MaxMCPYieldMs = 20000`（`20s`）**，扣除网关调度开销后留足 `5s` 以上安全余量。
- **后台持续运行 + `io` 精确续读**：若命令在 `15s` 内未结束，进程转入后台继续跑，网关立即返回当前已产生的 `stdout/stderr` 切片、作业 `id` 与精确字节游标（`next_stdout_seq` / `next_stderr_seq`）。智能体随后调用 `io` 跟进剩余输出直至拿到真实 `exit_code`，哪怕跑 30 分钟的编译任务也绝不触发超时断流，且配合 `request_id` 幂等表（`idempotency_keys`）杜绝断线重试导致的二次执行。

### 机制二：`OSC 133` 语义终端集成（持久 PTY 状态精准追踪）
在跨轮次持久化 PTY 会话中（[`local_session.go`](../../internal/engine/local_session.go)），传统的正则匹配提示符极易被命令输出污染。Magterm 采用现代终端模拟器（Ghostty、WezTerm、VS Code Terminal）通用的 **[OSC 133 FinalTerm 语义提示符协议](https://vtdn.dev/docs/osc/osc133/)**（`A` 提示符开始 → `B` 命令输入 → `C` 输出开始 → `D;exitcode` 命令结束），在保持纯正交互式 Shell 环境（`cd`、`export`、虚拟环境激活跨轮次延续）的同时，零侵入提取每条命令准确的退出码 `$?` 与当前工作目录 `$PWD`。

### 机制三：标准多模态回传与 `SEP-2640` 官方 Skills 扩展
- **多模态与结构化输出（[`result_content.go`](../../internal/gateway/result_content.go)）**：无需新增 `read_image` 工具，`exec` 通过 `encoding=image|audio|resource|resource_link|json` 直接将标准输出封装为原生 MCP `ImageContent`、`AudioContent`、`EmbeddedResource` 或 `StructuredContent`（单次类型化载荷上限 `4 MiB`，让出后可用相同 `encoding` 经 `io` 续读）。
- **标准 Skills 分发（[`gateway/skills.go`](../../internal/gateway/skills.go)）**：原生实现 [MCP 官方 Skills 扩展 SEP-2640](https://modelcontextprotocol.io/seps/2640-skills-extension)（`io.modelcontextprotocol/skills`），支持单次分页 `skills/list`（含完整 Frontmatter 与每文件 SHA-256 摘要清单，上限 `512` 文件 / `16 MiB`）、`skills/get` 与 `resources/read`（`skill://` URI）；对尚未支持该扩展的旧版宿主，自动通过 `nodes(action=skills/list|get|read)` 提供等价回退，不为单一宿主开私有后门。

## 3. `v0.9` 通用按需 MCP 代理契约（防上下文爆炸 + 免装远端拉起）

当前 `v0.8.3` 已通过 [`internal/capability/runtime.go`](../../internal/capability/runtime.go) 跑通了本机 `cua-driver` 的受控 `stdio` 租约代理（`90s` 空闲回收）。`v0.9` 将其推广为**通用第三方 MCP 代理运行态**，并正面解决行业最大的痛点——**工具上下文爆炸（Context Bloat）**。

### 为什么绝不能把下游 MCP 工具无脑全量平铺？
[Anthropic 官方 Tool Search 研究实测](https://www.anthropic.com/research/advanced-tool-use)指出：同时挂载 GitHub、Slack、Sentry 等多台常规 MCP 服务器时，仅工具 Schema 定义就会在对话开始前吞噬 **`~55K–72K` Token**，并在工具总数超过 **30–50 个**时导致模型选错工具的概率急剧上升；改用按需工具检索后，初始上下文消耗骤降至 `~8.7K` Token（节省超 **85%**），Opus 4.5 的 MCP 评测准确率从 `79.5%` 跃升至 **`88.1%`**。[Cloudflare Code Mode 实践](https://blog.cloudflare.com/code-mode-mcp/)同样证明，用极简检索与执行入口替代数千个平铺端点可将固定开销锁死在 **`~1,000` Token**。

### Magterm 自适应双轨代理策略（吸收 Magpie `mcp-router` 实战经验）
1. **宿主能力自适应分流**：
   - 对具备**客户端原生工具延迟加载 / 检索能力**的宿主（如开启 Tool Search 的 Claude Code、Claude Desktop、Codex、Antigravity），网关按 `<server>__<tool>` 命名空间输出已授权下游工具完整列表并保留 `_meta` 提示，交由宿主原生按需展开，同时不破坏前缀缓存（Prompt Caching）。
   - 对**会将全部工具每轮硬塞进上下文**的普通宿主，一旦该 Agent 获授的下游代理工具总数超过阈值（**`OnDemandThreshold = 10`**），网关自动收敛下游列表，仅在 5 个原生执行原语旁暴露按需检索与调用入口（复用 `nodes(action=discover|describe)` 与受控代理路由，或在独立代理端点暴露 `find_tools` + `call_tool`），并在 `initialize.instructions` 中用精炼摘要列出后端可用服务名与用途。
2. **远端节点零安装 `stdio` 代理生命周期**：
   - 当下游 MCP 绑定在远程 SSH 节点（如 `macserver` 上的 `cua-driver` 或内网服务器上的数据库 MCP）时，网关直接通过已建好的 `SSHControlPool` 复用通道拉起远端进程（`ssh -T node -- <cmd>`），严格将远端 `stdout` 留给 JSON-RPC 协议帧、`stderr` 截留进网关诊断环形缓冲。
   - **按需拉起与空闲回收**：添加或勾选服务时不立即启动子进程；首次调用时握手并缓存 Schema 卡片（`mcp_schema_cache`）；默认空闲 **`10 分钟`**（本机桌面驱动等高频敏感服务可设 `90s`，有状态服务支持显式 `keep_alive`）无调用则优雅关闭 `stdin` 并回收进程树；当下游发出 `notifications/tools/list_changed` 时向在线宿主实时转发刷新通知。

## 4. 行业标杆设计参考与取舍

| 参考对象 | 吸收的关键设计 | Magterm 的取舍与融合 |
| :--- | :--- | :--- |
| **[Anthropic Tool Search (`defer_loading`)](https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool)** | 核心高频原语常驻上下文（保住 Prompt Cache 断点），低频长尾工具按需检索展开 | Magterm 的 5 个执行原语天然就是最完美的“常驻高频核心集”，海量第三方 MCP 工具全部退居按需披露层 |
| **[Cloudflare Code Mode](https://blog.cloudflare.com/code-mode-mcp/) & Magpie `mcp-router`** | `hubOnDemandOver = 10` 阈值控制、中日英混合分词工具匹配、`instructions` 2000 字符精炼目录摘要、10 分钟空闲进程树回收 | 完整采纳自适应阈值与空闲回收机制；但因 Magterm 已原生拥有真实 Shell/PTY（`exec`），无需在网关进程内重复塞入 JS 解释器沙箱 |
| **[MCP 官方 SEP-2640 Skills 扩展](https://modelcontextprotocol.io/seps/2640-skills-extension)** | 单次 `skills/list` 携带完整 Frontmatter 与文件级 SHA-256 哈希，按需 `resources/read` 拉取正文与参考文件 | 原生作为一等公民实现，同时用 `nodes(action=skills/...)` 兜底旧客户端，做到“一套技能快照服务全部新老宿主” |
| **Ghostty / WezTerm [OSC 133 终端语义规范](https://vtdn.dev/docs/osc/osc133/)** | 在标准字节流中嵌入轻量转义锚点切分命令生命周期，而非包裹笨重的自定义 RPC 外壳 | 让持久 PTY 会话同时兼具 `~13ms` 极低延迟与结构化的命令完成状态感知 |

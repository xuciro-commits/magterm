# 02 · 双层领域模型与三视图折叠

> **核心设计张力**：系统内核必须足够正交，才能精确表达“哪个智能体、在哪台机器的哪个项目下、以什么会话和权限调用哪项能力”；但面向用户的界面必须极致克制，绝不能把内核的 6 张关系表原样甩给用户去理解。Magterm 用**“内核六实体正交建模 + 界面三视图心智折叠”**化解这一张力。

## 1. 内核层：六个正交领域对象

整个网关的数据面与控制面严格围绕以下 **6 个一级内核实体**构建，后续演进只丰富它们之间的关系与属性，绝不再发明第七个顶层概念：

| 内核对象 | 本质问题 | 独立身份与生命周期 | `v0.8.3` 权威存储表（[`internal/engine/store.go`](../../internal/engine/store.go)） |
| :--- | :--- | :--- | :--- |
| **1. Agent（智能体）** | **谁来使用** | 接入网关的外部宿主实例（本机 stdio 宿主或远端隧道客户端），拥有独立凭证摘要与在线观测态 | `clients`、`client_metadata`、`local_clients`、`tunnels` |
| **2. Node（终端节点）** | **在哪里执行** | 具备真实计算能力的机器环境（`local`、`ssh`、`reliable_ssh`），持有连接目标、系统探针与复用池 | `nodes`（运行时复用池见 [`ssh_exec.go`](../../internal/engine/ssh_exec.go)） |
| **3. Resource（能力资源）** | **有什么能力可用** | 网关可发现、索引、代理或分发的三大类资源：**MCP 服务**、**Skills 技能包**、**Programs 命令行程序** | `capability_bindings`、`skill_entries`、`skill_files`（`v0.9` 扩展通用 `mcp_servers`） |
| **4. Workspace（路径作用域）** | **在什么目录与边界下工作** | 节点上的受控根目录（`root`）及程序执行策略（完整 `shell` 或白名单 `programs`），充当项目级资源与权限的**作用域（Scope）** | `workspaces`（当前全局命名，目标演进为 `(node, path)` 绑定作用域） |
| **5. Session（执行会话）** | **如何保持连续上下文** | 正在运行或已归档的执行实例，涵盖单次 `exec` 作业、持久 POSIX PTY 会话（`OSC 133` 追踪 `$PWD`/`$?`）、本地 MCP 连接会话与幂等键 | `jobs`、`idempotency_keys`、`local_sessions` + 字节流日志（[`iolog.go`](../../internal/engine/iolog.go)） |
| **6. Grant（访问授权）** | **被允许做什么** | 连接 `Agent × Node × Resource × Workspace` 的显式授权边，控制节点范围、PTY、远程入口、执行前确认及高阶代理能力 | `client_grants`、`capability_grants`、`skill_grants` |

### 关键关系不变量
1. **资源与节点多对多绑定**：同一个逻辑资源（例如 `cua-driver` 或 `git`）在 `local` 与 `macserver` 上拥有各自独立的版本、权限探针与启停状态（主键 `(capability, node)`）。
2. **项目不是第四层资产所有权，而是作用域（Scope）**：比如 `/Users/ciro/Developer/platform` 不是独立于终端之外的机器，而是附着在 `local` 或 `macserver` 节点上的一个 `Workspace` 作用域。当智能体进入该作用域时，网关可按作用域收紧目录读写边界或叠加项目专属 Skills / MCP。
3. **读取说明不等于授予执行权**：向 Agent 分配一个 Skill（`skill_grants`）只允许其读取 `SKILL.md` 及附属参考文件；实际执行命令或调用桌面代理仍由 `client_grants` 与 `capability_grants` 独立裁决。

## 2. 为什么必须把 `Workspace` 从一级导航中折叠掉？

如果把内核的 6 个对象平铺成侧边栏的 6 个一级菜单（尤其是把「工作区 Workspaces」放在显眼位置），普通用户打开软件的第一反应必然是迷茫：*“我已经连上了本机和 Mac mini，为什么还要先去新建一个工作区才能让 Claude 帮我跑命令？”*

按照**“默认把用户当傻子，高阶能力按需渐进披露”**的原则，`Workspace` 的交互地位定死如下：
- **零配置隐式默认**：系统初始化及一键接入本地 Agent 时，自动创建并绑定指向用户主目录 `~`、开启完整登录 Shell 的默认 `home` 作用域（见 [`internal/gateway/local_clients.go`](../../internal/gateway/local_clients.go)）。用户全程无需感知 `Workspace` 的存在即可跨所有已授权节点工作。
- **高阶下沉为“终端/授权的路径属性”**：仅当用户存在以下两类明确诉求时，才在「终端详情」或「Agent 权限抽屉」中点开「受限目录 / 项目作用域」配置：
  1. **目录沙箱收敛**：限制某个外部隧道 Agent 只能访问指定仓库目录、甚至关闭完整 Shell 仅放行 `git` / `go` 白名单程序；
  2. **项目级能力自动挂载（`v1.0`）**：指定某节点下的仓库路径自动暴露仓库内的 `.agents/skills` 或项目专属 MCP。

## 3. 界面层：从 8 个零散面板收敛为“三大主心智 + 观测区”

### 当前 `v0.8.3` 侧边栏现状诊断
目前 [`internal/gateway/web/index.html`](../../internal/gateway/web/index.html) 侧边栏包含 **8 个内置面板 + 1 个插件槽位**（`Agent`、`会话`、`命令台`、`资源库`、`节点与目录`、`网关`、`桌面驱动`、`原语验证`、`路由与编排`）。其中：
- **概念层级错位**：「桌面驱动（Cua Driver）」本质只是 `资源库` 中的一项内置能力，却单独占据了一个顶层菜单；
- **调试工具与日常心智混排**：「命令台」与「原语验证」属于开发者自测/诊断工具，日常使用频率远低于三大核心对象。

### 目标 `v1.0` 三视图折叠契约

用户日常心智只回答三个直白问题：**谁在用（智能体） · 在哪跑（终端） · 有什么本事（资源库）**，其余全部归入运行观测与网关设置：

| 一级导航入口 | 回答的直白问题 | 承接与折叠的原面板内容 | 核心交互对标 |
| :--- | :--- | :--- | :--- |
| **1. 智能体（Agents）** | **哪些 AI 已经连进来了？能干什么？** | 原 `Agent` 面板 + 隧道入口配置 + 按 Agent 视角的节点/资源开关与 `↻ 重启` 按钮 | Magpie 主面板 + `By Agent` 授权矩阵 |
| **2. 终端（Nodes）** | **我有哪几台机器可用？连得通吗？** | 原 `节点与目录`（主列表展示 `local` 与 SSH 机器、延迟、在线态；`Workspace` 收敛为节点下的「受限目录与项目作用域」折叠区） | Tailscale Machines 设备列表 |
| **3. 资源库（Library）** | **机器上有哪些 MCP、Skills 和工具？** | 原 `资源库`（顶部 `MCP · Skills · 程序` 三分类切换）+ **收编原 `桌面驱动` 作为内置标杆能力详情抽屉** | Magpie `Library` 三标签页 |
| **4. 运行观测（Activity）** | **现在正在跑什么命令？卡在哪了？** | 原 `会话`（实时 PTY / 后台作业流 / 终止信号）+ 原 `命令台` / `原语验证` 合并为「快捷调试抽屉」，`网关` 沉入左下角状态栏入口 | Linear 极简侧栏 + 底部状态入口 |

> **演进过渡约束**：在完成前端面板合并前，后端 HTTP API（`/api/v1/clients`、`/api/v1/nodes`、`/api/v1/capabilities`、`/api/v1/skills`、`/api/v1/jobs`）保持 100% 向后兼容，不因 UI 折叠破坏现有自动化冒烟脚本（[`scripts/smoke.mjs`](../../scripts/smoke.mjs)）。

## 4. 行业标杆设计参考与取舍

| 参考对象 | 借鉴的设计机制 | 在 Magterm 中的落地转化 |
| :--- | :--- | :--- |
| **[Tailscale Grants 语法](https://tailscale.com/docs/reference/syntax/grants)** | 废弃早期繁琐的角色表与端口 ACL，统一收敛为 `src (谁) → dst (哪台机器) → app (哪项高层能力)`，且个人网络默认提供[全通初始策略](https://tailscale.com/docs/reference/examples/grants)再按需收窄 | `Grant` 内核统一表达 `Agent → Node → Capability/Skill`，新接入本地宿主默认采用 `OpenClientGrants()`（全节点通、允许 PTY、静默执行），用户点一下即可按节点或能力收紧 |
| **[Linear 本地优先交互哲学](https://performance.dev/how-is-linear-so-fast-a-technical-breakdown)** | 首屏零阻塞、主导航极度克制，把 Project / Cycle 等作用域做成行内可选标签而非前置必填门槛 | 消灭“先建 Workspace 再绑 Client”的前置流程；保持单页原生 WebView 瞬时切换，把耗时 SSH 探针异步化，绝不阻塞主界面渲染 |
| **Magpie `Library` 双向视图** | 在同一资源库中既支持“按资源勾选分配给哪些 Agent”，也支持“按 Agent 查看它拿到了哪些资源” | `v0.8.2–v0.8.3` 已复用该交互骨架构建 `capability_grants` 与 `skill_grants`，后续扩展至通用第三方 MCP 时完全沿用同一操作手势 |

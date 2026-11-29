# 03 · 零心智接入、热生效矩阵与双路兜底

> **交互最高准则**：**默认把用户当成不想看任何文档、不懂 JSON/SQLite 语法的普通人（第一条路：一键开关、默认全开静默、原位自动写库、行内礼貌重启）；同时永远为受限环境与极客留好透明可控的第二条路（路径可视、一键复制配置、字节级无损回滚与干净卸载）。**

## 1. 默认全开与静默执行策略（`OpenClientGrants`）

用户在 Magterm 面板点亮一个本机智能体的接入开关，诉求只有一个：“让它立刻能干活，别每查个目录都弹窗问我十遍”。因此本机引导流程采用 `OpenClientGrants()`（[`internal/engine/store.go`](../../internal/engine/store.go)、[`local_clients.go`](../../internal/gateway/local_clients.go)）作为开箱默认配置：

| 授权开关字段 | 开箱默认值 | 为什么这样定默认 | 用户如何随时收紧 |
| :--- | :--- | :--- | :--- |
| `allowed_nodes` | `["*"]` | 新加一台 SSH 服务器后无需再回每个 Agent 里补勾一遍 | 在 Agent 抽屉取消全通，仅勾选 `local` 或指定机器 |
| `allow_pty` | `true` | 交互式 REPL、密码提示与全屏 TUI 程序开箱即通 | 一键关闭伪终端，退回纯非交互流执行 |
| `confirm_before_exec` | `false`（静默） | 向宿主声明 `destructiveHint: false`，根除 `ls` / `cat` / `go test` 触发宿主确认弹窗轰炸 | 开启「执行前宿主确认」，恢复逐条手动审批卡片 |
| `cua-driver`（本机） | 已自动授予 | 让支持视觉的智能体开箱即可在后台非抢焦点操作桌面窗口 | 在资源库或 Agent 卡片单独关闭桌面代理开关 |
| `allow_remote_ingress` | `false` | **唯一默认关闭项**：本机客户端绝不默认暴露到 `18781` 公网隧道入口 | 仅在显式创建远程隧道客户端时单独开启 |

> **底层 API 与 UI 引导的分层保护**：底层存储构造函数 `DefaultClientGrants()` 仍保留最小权限 `["local"]` 以防裸 API 误创建越权凭证；仅管理员通过本地集成向导显式接入受信任桌面宿主时应用 `OpenClientGrants()`。

## 2. 第一条路 vs 第二条路：双轨接入架构

### 第一条路（默认零心智主路径）：原位备份 + 精准写库 + 礼貌重启
管理员点击客户端卡片主开关时，网关（[`internal/gateway/agent_restart_wiring.go`](../../internal/gateway/agent_restart_wiring.go)）在后台自动完成三步闭环：
1. **首次写入前只读快照备份**：在 `<store>/backups/<agent>/<filename>.before-magterm` 保存原始文件副本（已存在备份则绝不覆盖，防止二次同步冲掉最初干净状态）。
2. **按宿主原生格式外科手术式注入**：只增改 `magterm` 专属条目，完整保留用户原有的其他 MCP、主题与偏好字段：
   - **Gemini Desktop (`macOS`)**：以读写事务写入 `~/Library/Application Support/com.google.GeminiMacOS/Data/custom-local-mcp-servers.store`（SwiftData 表 `ZPERSISTENTCUSTOMLOCALMCPSERVER`，含精确 219 字节 `NSKeyedArchiver` 参数归档与预导出的 `ZSUPPORTEDOPERATIONSJSON` 工具注解缓存），并同步 `NSUserDefaults` 启用位；同时兼容写入 `~/.gemini/settings.json`。
   - **Claude Desktop / Claude Code / Zed**：按客户端类型分别精准合并 `~/Library/Application Support/Claude/claude_desktop_config.json`、`~/.claude.json` 或 `~/.config/zed/settings.json`。
   - **Codex CLI / Desktop**：在 `~/.codex/config.toml` 中幂等维护带 `# --- magterm mcp start/end ---` 边界锚点的 `[mcp_servers.magterm]` 段。
   - **Cursor / Antigravity / VS Code**：分别合并 `~/.cursor/mcp.json`、`~/.gemini/antigravity/mcp_config.json` 与 `Code/User/mcp.json`。
3. **进程陈旧检测与行内 `↻ 重启`**：通过 `wiring-state.json` 记录配置摘要变更时间戳 `ChangedAt`，对比宿主当前运行进程的启动时刻（`ps -axo pid=,ppid=,etime=,command=`）。若宿主启动早于最新落盘配置，卡片自动将 `RestartNeeded` 置为 `true` 并亮起琥珀色 **`↻ 重启`** 按钮——点击后先走 `osascript` 优雅退出并轮询最长 `15s`，确认进程排空后再重新拉起宿主应用（`POST /api/v1/integrations/local/{name}/restart`）。

### 第二条路（兜底与极客路径）：完全透明的手动接管抽屉
当宿主运行在沙箱容器、自定义配置目录、远端机器，或用户拒绝自动改写文件时，展开卡片右侧的 **`详情 ›`** 抽屉即可走通第二条路：
- 展示当前识别到的**真实配置文件路径徽章**与落盘状态（如 [`gemini_setup.go`](../../internal/gateway/gemini_setup.go) 只读核查 SwiftData 是否已存在匹配命令，避免重复添加）；
- 提供一键复制**完整可执行启动命令行**与对应宿主的**标准 JSON / TOML 配置片段**；
- 提供一键唤起目标桌面应用按钮，用户手动粘贴同样在 10 秒内完成接入。

## 3. 静默热生效 vs 需宿主重启：权威判定矩阵

绝不在不需要重启的时候打扰用户重启，也绝不在必须重启才生效时欺骗用户“已生效”。网关通过 `LocalView.EffectMode` 与 `RestartNeeded` 严格区分两类变更：

| 用户修改的配置项 | 生效方式 | 延迟 | 底层技术原因 | UI 反馈行为 |
| :--- | :--- | :--- | :--- | :--- |
| **开关节点访问权**（`allowed_nodes`） | **静默热生效** | `0 ms` | 每次 `exec / session / nodes` 均实时从 SQLite 读取最新 `Principal` 权限 | 保存即生效，**不出**重启按钮 |
| **开关交互式 PTY**（`allow_pty`） | **静默热生效** | `0 ms` | `session(action=open)` 与 `exec(pty=true)` 在网关侧实时拦截校验 | 保存即生效，**不出**重启按钮 |
| **开关本机桌面代理**（`cua-driver`） | **静默热生效** | `0 ms` | `capability_grants` 在每次代理调用与 `nodes(discover)` 时实时重验 | 保存即生效，**不出**重启按钮 |
| **启停与分配 Skills**（`skill_grants`） | **静默热生效** | `0 ms` | `skills/list` 与 `resources/read` 禁用了持久缓存并在每次读取时重验授权 | 保存即生效（注：若宿主自身只在会话开场拉取一次技能列表，新建对话即可见） |
| **修改目录边界 / 程序白名单** | **静默热生效** | `0 ms` | `Workspace` 根路径与 `shell` 策略在每次创建作业时动态加载 | 保存即生效，**不出**重启按钮 |
| **吊销客户端凭证**（`revoked`） | **静默热生效** | `0 ms` | 下一次 HTTP / stdio 桥接请求在鉴权中间件直接返回 `ErrDenied` | 立即阻断并自动擦除外部注入配置 |
| **首次开启 / 关闭客户端接入** | **需重启宿主** | 重启后 | 绝大多数桌面宿主仅在进程启动时读取本地 `mcpServers` 配置文件拉起 stdio 子进程 | 自动写盘 + 若宿主正在运行则亮起 **`↻ 重启`** |
| **翻转「执行前宿主确认」**（`confirm_before_exec`） | **需重启宿主** | 重启后 | 宿主在 `initialize` + 首次 `tools/list`（及 Gemini SwiftData `ZSUPPORTEDOPERATIONSJSON`）缓存了工具的 `destructiveHint` 注解 | 仅当该布尔值翻转时重写宿主配置并亮起 **`↻ 重启`**（见 [`http.go`](../../internal/gateway/http.go)） |
| **增删下游代理 MCP 工具（`v0.9`）** | **视宿主能力** | 实时 / 重启 | 支持 `notifications/tools/list_changed` 或按需检索的宿主实时可见；静态缓存宿主需重连 | 对静态宿主按需提示刷新或重启 |

## 4. macOS 标准应用生命周期与零脏残留卸载契约

### 固定签名锚定 TCC 隐私授权（破除 `cdhash` 失忆陷阱）
在 macOS 上，系统隐私数据库（TCC：辅助功能、屏幕录制、全盘访问）并非按应用名记录授权，而是校验二进制代码的 **Designated Requirement（指定代码要求）**。若采用临时自签（ad-hoc `codesign -s -`），TCC 会把权限死绑在当前二进制的 `cdhash` 哈希上——哪怕重新编译改动一个字节，系统就会静默拒绝权限（[macOS TCC `cdhash` 机制解析](https://nick-liu.com/posts/tcc-cdhash-trap/)）。
Magterm 统一使用固定 Apple Developer Team 身份（`J8NX4X6YZZ`）签名打包 `/Applications/Magterm.app`（`~22 MB` 独立包，`otool -L` 仅依赖系统原生 `libSystem`、`CoreFoundation` 与 `Security` 框架，[`internal/tcc`](../../internal/tcc) 通过 `purego` 直接读取真实授权态），保证版本升级后辅助功能与录屏授权永久延续。

### `v0.9` 字节级可逆账本与一键干净卸载（目标契约）
当前 `v0.8.3` 已具备首次 `.before-magterm` 备份与单条目摘除逻辑；`v0.9` 将升级为对标 Magpie `applied + stash` 的精细可逆卸载闭环（`magterm uninstall --restore` 及桌面菜单「清理配置并卸载」）：
1. **精细账本（`Applied + Stash`）**：记录网关写入每个外部文件的精确键名与覆写前的原值快照；用户后来在外部文件里自行新增的其他 MCP 服务器在回滚时**原封不动保留**；若用户手动把 `magterm` 条目改成了自定义参数，识别为用户资产，提示确认而不粗暴抹除。
2. **三步无残留自清理**：① 遍历所有已接入宿主还原外部配置/数据库；② 卸载并删除 `~/Library/LaunchAgents/dev.magterm.daemon.plist` 常驻服务；③ 按用户勾选清理 `~/.magterm/` 数据目录，随后用户把 `/Applications/Magterm.app` 拖入废纸篓即实现 100% 零系统残留。

## 5. 行业标杆设计参考与取舍

| 参考对象 | 借鉴的核心细节 | Magterm 的工程落地 |
| :--- | :--- | :--- |
| **Magpie `agent-wiring` 与 `apprestart`** | `AppBehind` 启动时间差判定、行内非模态 `↻ Restart` 按钮、`applied + stash` 只撤回自身写入而不伤用户手写配置 | 完整吸收其进程检测与礼貌重启体验，并针对 `Gemini.app` SwiftData 二进制归档格式专门定制了安全事务写库器 |
| **Apple TCC 与 [Hermes Agent 签名实践](https://github.com/NousResearch/hermes-agent/issues/68618)** | 用稳定 `Bundle ID + TeamIdentifier` 取代 ad-hoc 签名，根治每次构建丢失辅助功能与录屏权限的痛点 | 固化在构建脚本与 `internal/tcc` 原生 `purego` 探针中，零 Python / 零外部脚本依赖 |
| **Homebrew / Nix 幂等声明式配置** | 所有外部副作用均通过临时文件写入后原子 `rename`，中断不留半截损坏的 JSON / TOML | 全部 JSON、TOML 与状态账本统一走 `.tmp` + `0600` 权限原子替换 |

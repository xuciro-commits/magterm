# Magterm

通用智能体执行资源网关（Agent → Magterm → Terminal）。本机是一个执行节点，SSH 远端无需预装 Magterm。纯 Go 单二进制（`CGO_ENABLED=0`）。

产品设计见 [design.md](docs/design.md)，研发进度见 [roadmap.md](docs/roadmap.md)。macOS 原生桌面入口与 Web 管理控制台共用后台服务；退出桌面界面不会停止网关。

Magterm 不重新封装操作系统命令，也不充当另一套 IDE：AI 直接使用熟悉的原生 Unix / Shell 命令工作，底层完整保留登录环境、独立 `stdout`/`stderr`、原始 `stdin`、无损二进制字节流、退出码与信号、POSIX PTY 伪终端、跨轮次持久化会话，以及对命令语义完全透明的跨设备连接。

## 核心架构与五项执行原语

MCP 的 **5 项核心执行原语** 保留原生终端语义；标准资源与 Skills 扩展独立演进：

| 原语 | 语义对标 | 能力说明 |
| :--- | :--- | :--- |
| `exec` | `ssh node "cmd"` | 单次执行原生登录 Shell (`$SHELL -lc`) 或直接 `argv`；保留真实登录环境、独立 `stdout` 与 `[stderr]`、退出码与信号、Base64 无损二进制、`request_id` 断线幂等去重及 `timeout_s=0` 无限后台运行 |
| `session` | `ssh -tt node` | 管理本机或免装 SSH 节点的跨轮次持久化 Shell / PTY 会话（`open` / `exec` / `resize` / `list` / `close`），通过 `OSC 133` 语义钩子精确追踪 `$?` 与 `$PWD` |
| `io` | Unix `read`/`write`/`kill` | 事件驱动的原始流读写与信号控制：写入文本/二进制 `stdin`、关闭 `EOF`、发送 `SIGINT`/`SIGTSTP`/`SIGCONT`/`SIGTERM`/`SIGKILL`，按精确游标分流读取输出 |
| `jobs` | `jobs -l` | 列出活跃持久会话与后台进程状态 |
| `nodes` | 节点路由与复用池 | 列出当前客户端获准访问的计算节点、连接状态机（`ready`/`reconnecting`/`offline`）与 `ControlMaster` 复用延迟 |

## MCP 资源库

资源库 → MCP 服务器 → 添加 MCP。选择本机程序、HTTP 服务或已连接的 SSH 终端，保存后启用、检查连接并分配智能体。HTTP 支持 Streamable HTTP 与可选 Bearer 令牌，SSH 复用已有连接，无需远端安装 Magterm。支持按需工具摘要、完整 Schema 与类型化调用；不全量铺开下游工具。

五个执行原语保留：`nodes(action=mcp/list)` 查找已授权服务，`nodes(action=mcp/tools,capability=ID)` 查看工具，`nodes(action=mcp/describe,capability=ID,operation=NAME)` 获取 Schema，`exec(node=listed_node,capability=ID,operation=NAME,arguments={...})` 调用。当前调用超时 18 秒，长任务异步续读、OAuth 登录、旧式 HTTP SSE 与通用下游资源/提示转发尚未接入；关闭资源不撤回已有完整 Shell 权限。

## Skills（v0.8.3）

资源库 → Skills → 导入技能文件夹（含 SKILL.md 和附件），检查清单后启用、分配给 Agent。内置 computer-use 技能提供后台桌面操作指南，不会增加执行权限。支持 SEP-2640 标准扩展 skills/list、skills/get 与 resources/read，以及旧宿主的 nodes(action=skills/list|skills/get|skills/read) 兼容入口。每个文件都有 SHA-256 清单；导入默认关闭，按 Agent 授权，不修改原始文件。现阶段为网关托管快照；终端/项目扫描和第三方 MCP 通用注册尚未开放。

## 资源库（v0.8.2）

在「资源库」中选择机器、启用已知资源、检查程序版本，并为已有完整终端权限的 Agent 单独开启本机桌面操作。不开启不会新增执行权；也不会限制已有完整 Shell。

五个原语保持不变：`nodes(action=discover)` 查找能力，`nodes(action=describe,node=local,capability=cua-driver,operation=get_window_state)` 查看操作说明；`exec(capability=cua-driver,operation=list_windows,arguments={})` 通过独立授权的原生代理调用。未经代理授权，可在既有 Shell 权限范围内使用 CLI。默认后台操作，不抢占真实鼠标。客户端兼容性记录不等于自动探测模型视觉能力。

## 标准 MCP 多类型结果（v0.8.1）

五项原语保持不变。非 PTY 的 `exec` 可显式指定 `encoding`：

| encoding | 结果 |
| --- | --- |
| utf8 / base64 | 兼容原有文本 / 无损二进制切片 |
| image | PNG、JPEG、GIF 的 MCP ImageContent |
| audio | 可识别音频的 MCP AudioContent |
| resource | stdout 作为 EmbeddedResource |
| resource_link | 显式 HTTPS URI、name 的 JSON 对象作为 ResourceLink（不自动读取 URL） |
| json | JSON 对象作为 StructuredContent，并保留原始文本 |

例如 `{"command":"cat screenshot.png","encoding":"image"}`。类型化输出限制 4 MiB；任务让出后用同一 job id 的 `io` 和同一 encoding 读取完整 stdout。没有新增文件读取权限，客户端仍需具备原有执行授权。客户端是否展示多媒体由其自身决定。

连接状态分别观测控制面、协议发现、鉴权调用和远端交付统计；通过 SSE 推送，断线时标记状态过期。兼容旧版 initialize 和新版 server/discover。

## 双层免装原生 SSH 架构

只要本机能免密 SSH 登录目标设备（Mac mini、Linux 服务器、路由器或边缘工控机），**远端无需预装 Magterm 服务、无需配置节点令牌**即可获得与操作本机完全一致的原生体验：

- **Native SSH (`mode: "ssh"`)**：基于 OpenSSH `ControlMaster` 长连接复用（`ControlPersist=10m`）单跳直连执行，局域网/Tailnet 短命令延迟低至 `~10–30ms`。
- **Reliable SSH (`mode: "reliable_ssh"`)**：按需在远端 `~/.cache/magterm-remote/<id>/` 拉起零依赖 POSIX 守护进程组，即使 SSH/Tailscale 网络闪断，远端构建与测试任务依然持续运行，恢复网络后按精确字节游标无损续传日志且绝不重复执行。

## 三权分立的显式安全边界

1. **目录与完整 Shell 权限**：工作区独立控制是否开启完整 Shell（否则仅允许白名单程序），客户端独立控制是否允许创建交互式 **PTY 伪终端**（`allow_pty`）。
2. **跨节点路由与确认权限**：通过本机引导一键接入的受信任桌面宿主默认开启全节点通达（`allowed_nodes: ["*"]`）与静默执行（`confirm_before_exec: false`），静默是产品默认，用户可随时按单节点收紧授权或主动开启确认；宿主自身审批仍可能生效；底层裸 API 创建凭证仍默认最小权限 `["local"]`。
3. **远程网络暴露权限**：管理控制台固定绑定回环 `127.0.0.1:18780`；供 Tailscale Serve / Funnel / Aperture 使用的受限入口独立监听 `127.0.0.1:18781/mcp`，强制拒绝管理员令牌，且仅放行显式开启 `allow_remote_ingress=true` 的 `mt_` 客户端令牌。

## 快速使用与验证

```sh
make build
make test  # 日常优先运行改动相关的定点测试
# 发版时：MAGTERM_PLAYWRIGHT=/path/to/playwright/package.json make verify

./bin/magterm install                                           # 安装/重载 macOS LaunchAgent 常驻守护进程
./bin/magterm node add macserver macserver --mode reliable_ssh  # 免装远端服务一键挂载 SSH 节点
./bin/magterm token                                             # 获取本机控制台管理员令牌
./bin/magterm desktop                                           # macOS 原生桌面窗口与状态栏
./bin/magterm desktop --tray                                    # 仅启动状态栏
./bin/magterm dashboard                                         # 保留浏览器 Web 控制面
```

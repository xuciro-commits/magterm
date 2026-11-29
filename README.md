# QuickRun

本地执行网关。Go 模块化单体，官方 MCP Go SDK，内嵌 Web 控制台，纯 Go SQLite。
运行时不依赖 Python、Node.js、Docker 或外部数据库。

## 快速开始（macOS）

```sh
make build
./bin/quickrun serve
# 另一个终端
./bin/quickrun token
./bin/quickrun dashboard
```

浏览器打开 http://127.0.0.1:18780，粘贴本机管理员令牌。当前标签页使用 sessionStorage 保存已验证的登录凭据，刷新时重新验证；退出登录或凭据被拒绝时清除。不写入 localStorage，不保证关闭标签页后继续登录。
也可通过 CLI 注册可信项目及签发客户端令牌：

```sh
./bin/quickrun workspace add example /absolute/project/path --programs git,go,make
./bin/quickrun client add gemini-local example
./bin/quickrun exec example -- git status -sb
```

仅明确指定 `--shell` 才允许该工作区使用任意 Shell 语法。
客户端令牌仅返回一次，服务端存储 SHA-256 摘要。
标准输入输出 MCP：客户端启动 `bin/quickrun` 的绝对路径，参数为 `mcp`，
环境变量 QUICKRUN_TOKEN 为对应客户端令牌。
流式 HTTP MCP：http://127.0.0.1:18780/mcp，
请求头 Authorization: Bearer CLIENT_TOKEN。
适配器在守护进程不可用时直接报错，不会回退为本地执行。
已有隧道客户端可在其自身权限与连接策略允许时启动 stdio 适配器。
QuickRun 不创建公网监听或隧道。

```sh
./bin/quickrun install  # 安装 macOS 用户级 LaunchAgent
./bin/quickrun status
./bin/quickrun uninstall
```

手动服务与 LaunchAgent 二选一。默认数据目录 ~/.quickrun，
可通过 QUICKRUN_HOME 指定隔离目录。自定义本机地址时，
客户端设置 QUICKRUN_URL，服务端使用 --addr。

## 架构

一个守护进程统一负责工作区策略、授权和任务准入。
CLI、Web、HTTP MCP 与 stdio MCP 共用执行链路。
SQLite WAL 存储工作区、客户端、任务元数据及审计事件，限长日志文件存储输出。
独立监督进程（同一二进制的 worker 子命令）管理每个任务的进程组。
监督进程存续时，任务可跨客户端断开和守护进程重启；心跳失效标记为失联，不自动重试。
监督进程负责超时与取消；run/wait 最多等待 25 秒，返回任务 ID 供后续查询。
默认超时 600 秒，最大 7200 秒；最多八个活跃任务，每个任务最多存储 16 MiB 日志。
日志支持字节偏移读取，界面通过轮询刷新。暂不支持交互式终端。

## 信任边界

本版本用于单一可信操作系统用户。工作区及程序允许列表是请求层授权，
**并不限制已授权子进程能够访问的操作系统资源**。
Git、Go、Make 等程序可以执行任意代码；Shell 模式拥有本机用户的 Shell 能力。
不得向不可信方签发令牌；不可信代码应在专用低权限账户及操作系统、容器或虚拟机隔离下运行。
QuickRun 不绕过上游客户端的沙箱、审批或工具策略。

仅监听回环地址；验证 Host/Origin；使用 Bearer 令牌；数据目录权限受限；
工作区显式授权；请求不能注入宿主环境变量。撤销客户端会取消其活跃任务。
命令及输出可能包含敏感信息，不要把秘密放入命令参数。
本机管理员可访问全部任务。禁止直接开放到公网。
TLS、远程身份、细粒度审批、PTY、资源隔离、安全端口及浏览器管理、Windows 支持仍待开发。

## 测试

- `make test`：单点及 HTTP 授权测试。
- `make build`：构建纯 Go 二进制。
- `node scripts/smoke.mjs`：隔离环境真实执行、CLI/MCP/API、日志、越权拒绝、撤销、取消和服务重启。
- 可将 QUICKRUN_PLAYWRIGHT 指向已安装 @playwright/test 的 package.json，附加真实 Chrome 界面验收。

## ChatGPT 安全 MCP 隧道（v0.2）

在 Web 控制台选择「客户端与授权 → 添加客户端 → ChatGPT」。
先在 OpenAI 平台创建专用隧道并关联目标 ChatGPT 工作空间，
再创建有 Tunnels Read + Use 权限的运行时 API Key。
填写名称、QuickRun 工作区、隧道 ID、运行时 Key，确认执行授权并创建。

- 隧道管理：https://platform.openai.com/settings/organization/tunnels
- 运行时密钥：https://platform.openai.com/settings/organization/api-keys
- 官方说明：https://developers.openai.com/api/docs/guides/secure-mcp-tunnels

macOS 版本使用已安装的官方 tunnel-client（`brew install openai/tools/tunnel-client`）。
每个连接由独立的 launchd 服务管理，使用专有目录、随机本地健康端口及独立 MCP 客户端授权。
启动时清除其他隧道环境配置，运行时 Key 与本地 MCP 令牌存于权限为 0600 的本机文件，
不出现在命令行参数、API 返回或任务日志中。管理员应保护此目录及本机用户身份。
停止只停止隧道；撤销会取消客户端活跃任务并撤销其本地执行权限、清理连接密钥。
QuickRun 重启时按持久化启用状态恢复连接；不修改其他工具的隧道配置。

仅当官方健康检查、就绪检查、成功控制面轮询均通过，才显示「隧道已就绪」。
首次仍须在 ChatGPT 插件中添加自定义 MCP 服务器、选择隧道、确认风险并创建插件。
隧道在线不代表 ChatGPT 插件已创建；私有隧道不用于公开插件分发。
本版本未实现 mTLS、企业代理参数、远程隧道 CRUD 或自动创建 ChatGPT 插件。

新增验收：
- `go test ./...`：连接授权、密钥隔离、停止、重启、更新密钥、撤销。
- `QUICKRUN_TEST_NATIVE=1 go test ./internal/tunnel -run TestNativeLaunchdLifecycle -count=1`：
  真实 macOS 服务启停，模拟隧道客户端，不连接公网。
- `node scripts/tunnel-smoke.mjs`：实际官方 tunnel-client 与本机模拟控制面（故意拒绝），验证配置及健康状态，不发送真实密钥。
- 原 Chrome 测试覆盖 ChatGPT 类型向导及模拟连接状态，不宣称真实云端已接通。

## 本地 AI 客户端接入（v0.3）

「客户端与授权 → 添加客户端」按平台提供两类连接方式：

- ChatGPT：官方安全隧道，QuickRun 管理本地 tunnel-client，ChatGPT 中仍需首次手动创建插件。
- Gemini Mac App、Claude Desktop、Codex、Cursor、VS Code：客户端负责启动 stdio MCP 适配器，适配器经回环 HTTP 访问唯一的常驻执行服务。选择工作区、确认授权后生成专属命令；Claude Desktop / Cursor 提供 JSON 配置，Codex 提供 TOML 配置。VS Code 可直接选择 Command (stdio)。

Gemini Mac App 的「自定义关联应用 → 本地 MCP」填写名称、说明与生成的完整命令，点击 Next 并确认权限。无需提供 Google API Key、OpenAI 隧道或公网端口。
QuickRun 同时提供「复制命令并打开 Gemini」快捷入口与手动接入；「检查本地配置」仅读取 Gemini 当前 SQLite 存储中与命令匹配的记录，不能替代宿主应用的授权或在线状态。若 Next 持续等待，先刷新列表，避免重复添加。不会写入 Gemini 的私有 Core Data 数据库。

本地配置示例（由控制台按实际安装位置、数据目录、端口生成）：

```sh
/path/to/quickrun mcp --client gemini-local --home /path/to/state --url http://127.0.0.1:18780
```

命令不含密钥；专属令牌保存在对应本地连接的 0600 私有文件中。
适配器启动时核对授权身份，守护进程不可用或授权失效时直接失败；不回退执行。
具名 stdio 适配器在 MCP 初始化完成（或首次成功工具调用）后登记独立会话，每 5 秒续约；正常退出注销，18 秒无心跳判为离线异常。控制台显示在线会话数、活跃任务数及最近活动；同一客户端的多个会话互不影响。守护进程重启后租约与心跳可恢复。旧适配器须重新启动才会报告实时连接。旧版 last_seen 只作为历史活动记录。
撤销授权后删除专属令牌、禁止后续调用并取消该身份的活跃任务。
此功能不修改其他客户端配置、不代替宿主的权限审批、不绕过沙箱。
请仅在可信本机用户环境使用；工作区授权不构成操作系统隔离。

当前 Gemini App 启动 MCP 子进程的行为已在本机进程树确认。
隔离 smoke 测试使用真实命令启动新适配器，验证 MCP 握手、执行、状态、越权拒绝及撤销；
Chrome 测试验证 Gemini 添加入口与生成命令。各客户端自身的首次授权仍需用户完成。

## 客户端编辑与删除（v0.4）

客户端支持编辑显示名称和授权工作区；内部 ID、平台类型和接入命令不变。
切换工作区会取消该身份的活跃任务，后续调用使用新的权限。
ChatGPT 运行时密钥通过连接详情更新，隧道 ID 仍是该连接的固定身份。
撤销授权保留列表记录；删除先撤销、停止关联隧道，再移除列表及连接配置。
保留历史任务、审计与已退役内部 ID，防止旧配置误连到新身份；可用新的 ID 和相同显示名称重新添加。
删除仅影响 QuickRun，不会自动修改 Gemini、ChatGPT 或其他应用的插件配置。

CLI: `quickrun client edit ID "显示名称" WORKSPACE`、
`quickrun client revoke ID`、`quickrun client delete ID`。
HTTP: PATCH /api/v1/clients/{name} 编辑；
POST /api/v1/clients/{name}/revoke 撤销；
DELETE /api/v1/clients/{name} 删除（v0.3 的 DELETE 仅撤销，现已拆分语义）。

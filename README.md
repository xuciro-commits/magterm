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

浏览器打开 http://127.0.0.1:18780，粘贴本机管理员令牌。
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

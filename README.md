# Magterm

AI 的执行网关。任何 MCP 客户端用同一组五个工具，就能在你的电脑、SSH 主机和 NAT 后面的机器上执行真实命令；你随时可以暂停、停止、批复和捎话。

[产品主页](https://xuciro-commits.github.io/magterm/) · [下载](https://github.com/xuciro-commits/magterm/releases/latest) · [产品设计](docs/design.md) · [路线与边界](docs/roadmap.md)

## 架构

```text
AI 客户端（MCP stdio / HTTP /mcp / CLI）
      │  exec · session · io · jobs · nodes        ← 唯一的公共工具面
      ▼
┌─ Magterm 网关（单个 Go 二进制，常驻在你的电脑）──────────────────────┐
│  身份与授权 → 任务 · 连接 · 流控 → SQLite（唯一权威状态）            │
│  能力目录：collab issue human catalog glass cua-driver agent-browser │
│            mcp-*（外部 MCP 插件）                                    │
└────┬──────────────┬─────────────────────┬───────────────────┬────────┘
   本机执行      SSH / Reliable SSH    受控端（直连 / 盲中继）   脚本端（Python / Node）

你：桌面控制台 · 托盘 · 手机（扫码配对，只做看护）
```

- **工具面固定**：只有五个原语。新能力都走 `exec(capability=...)`，用目录发现，不会新增第六个工具。
- **哪里都能到**：本机、SSH、装了受控端的机器、只能跑脚本的受限环境；双方都没有公网地址时走加密盲中继。
- **你握着控制权**：连接必须认证；通过之后命令静默执行，不逐条弹窗。靠一键暂停和停止、键鼠礼让、手机通知来掌控。

## 5 分钟上手

**1. 安装。** 从 [Releases](https://github.com/xuciro-commits/magterm/releases/latest) 下载。

| 平台 | 资产 |
| --- | --- |
| macOS（Apple 芯片） | `Magterm-macos-arm64.zip`，解压后把 `Magterm.app` 放进 `/Applications` 并打开 |
| Windows | `magterm-windows-amd64.zip` / `magterm-windows-arm64.zip` |
| Linux | `magterm-linux-amd64.tar.gz` / `magterm-linux-arm64.tar.gz` |

二进制安装后运行 `magterm install` 注册用户级后台服务。

**2. 接入 AI 客户端。** 两种方式任选其一。

```json
{ "mcpServers": { "magterm": { "command": "/Applications/Magterm.app/Contents/MacOS/magterm", "args": ["mcp"] } } }
```

这是多数 MCP 客户端通用的 stdio 写法。需要 HTTP 时，端点是 `http://127.0.0.1:18780/mcp`，请求头带 `Authorization: Bearer <令牌>`。给每个 AI 单独发一个客户端令牌，在控制台「我的 AI」里创建，或用 `magterm client add NAME WORKSPACE`。

**3. 让 AI 跑第一条命令。**

```text
exec(command="uname -a", cwd="/path/to/project", task="一句话说明在做什么", done="完成标准")
```

第一条命令带上 `task`，网关就会自动给这段对话挂上工位。回执里会给出 `handle=ch_...`，之后每次调用都原样带回。

**4. 加一台远程机器。**

- 有 SSH：`magterm node add 名字 user@host --mode reliable_ssh`，对方不用装任何东西。
- 没有入站 SSH 或在 NAT 后面：在控制台「我的电脑」生成连接命令（macOS/Linux 是 `curl` 一行，Windows 是 `irm` 一行），在对方机器上执行。
- 连什么都装不了的环境：控制台提供纯标准库的 Python / Node 脚本。

之后用 `exec(node="名字", command="...")` 调用，用 `nodes()` 看在线状态和链路。

**5. 手机看护。** 控制台「手机连接」显示配对二维码和 6 位码，5 分钟有效、只能用一次。需要先配置公网中继，或用 `magterm serve --relay-addr :18444` 开启内置回连。

## 最常用的调用

| 要做什么 | 调用 |
| --- | --- |
| 跑命令（15 秒内没完会让出） | `exec(command=..., cwd=..., task=...)` |
| 接着读长任务输出 | `io(id=任务ID, cursor=上次的 next_cursor)` |
| 查有哪些任务在跑 | `jobs()` |
| 开可持续交互的 Shell | `session(action="open")`，再用 `io` 写入和读取 |
| 在远程机器上执行 | `exec(node="名字", command=...)` |
| 看有哪些机器和能力 | `nodes()` |
| 找一个能力怎么用 | `exec(capability="catalog", operation="search", arguments={"query":"..."})` |
| 请主人确认或输入 | `exec(capability="human", operation="ask", arguments={"prompt":"..."})` |
| 收信 / 发信 / 交班 | `collab` 的 `inbox` / `send` / `done` |

## 五个原语

| 原语 | 职责 |
| --- | --- |
| `exec` | 执行命令、程序或能力；二进制无损输出；长任务自动让出后续读 |
| `session` | 持久 Shell / PTY 会话：打开、执行、改窗口尺寸、关闭；`action="visible"` 在用户桌面开终端 |
| `io` | 按字节游标续读输出、写入输入、发 EOF 与信号、领回异步任务与人工批复 |
| `jobs` | 查询进程任务、持久会话和异步能力调用的状态 |
| `nodes` | 发现机器、链路健康、外部 MCP 插件、操作技能和桌面能力 |

契约细节见 [产品设计](docs/design.md#3-执行契约)。

## 能力

都通过 `exec(capability=..., operation=..., arguments=...)` 调用。

| 能力 | 用途 |
| --- | --- |
| `collab` | 多 AI 协同：`checkin` 登记角色、`board` 看板、`send` / `reply` / `inbox` / `ack`、`wait` / `wake`、`withdraw`、`done` 交班。详见 [协同设计](docs/collab-design.md) |
| `issue` | 本地 Issues：`create` / `list` / `get` / `update` / `report`，与桌面、手机共用同一份数据。详见 [Issues](docs/issues.md) |
| `human` | 向主人请求确认、验证码或口令，任务跨重启保持 `waiting_for_human` |
| `catalog` | 搜索、查看能力和操作的参数 |
| `cua-driver` / `agent-browser` / `glass` | 桌面操控、浏览器、画面接管；按需挂载 |
| `mcp-*` | 你在控制台挂载的外部 MCP 服务 |

## 你怎么握住控制权

| 手段 | 说明 |
| --- | --- |
| 暂停 / 停止全部任务 | 顶栏、托盘、手机都有，一键生效 |
| 键鼠礼让 | 检测到物理键鼠操作，AI 的桌面操控自动避让 5 秒 |
| 手机批复与通知 | 加密锁屏推送；手机能暂停、停止、批复确认、给 AI 捎话，**不能**执行任意命令 |
| 执行记录 | 控制台「命令与终端」按 AI、节点、目录分组，展开看输入、输出和错误 |
| 捎话 | 点任意在岗 AI 的工牌发一句话，下一次工具返回时它会收到，不污染命令输出 |

## 控制台

七个入口：我的 AI · 我的电脑 · 命令与终端 · 手机连接 · AI 对话 · Issues · 扩展与系统（含系统权限与桌面、操作技能、外部插件、软件升级）。

## 提醒

1. **返回不等于完成。** `exec` 默认 15 秒让出，拿到任务 ID 后用 `io` 续读、`jobs` 查状态。
2. **`effect: unknown` 不要重放。** 它表示命令可能已经执行；`effect: none` 才是确定没有投递。
3. **每次调用带回 `handle`。** 不带，网关无法把调用归到你的工位，多开对话会混在一起。
4. **调用明细只存在内存里。** 只保留本次运行期间最近 256 条，重启就清空；历史任务的输出另存在 SQLite。
5. **系统授权要人在设备前点。** macOS 的辅助功能、屏幕录制、完全磁盘访问无法远程授予。授权后若仍显示未就绪，重启对应进程；用 `magterm permissions` 查看实际状态。
6. **换签名证书会丢授权。** macOS 把授权绑定在签名身份上，社区版升级要保持同一证书。
7. **别把管理员令牌给 AI。** `magterm token` 输出的是管理员令牌；AI 用各自的客户端令牌，权限、节点范围和远程入口都可以单独限制。
8. **默认只监听本机。** 网关 `127.0.0.1:18780`；要从别的机器访问，需要 `--allow-remote`，建议改走中继。受限入口 `:18781` 只对开启了 `--remote-ingress` 的客户端开放。
9. **手机配对没有二维码？** 说明还没配置公网中继，也没开 `--relay-addr`。
10. **命令和输出可能含敏感信息。** 执行记录仅管理员可读；环境变量、stdin 和能力参数不会写进调用记录。
11. **升级不会自动安装。** 每 6 小时检查一次，由管理员确认；升级不会自动重放结果未知的调用。

## 命令行速查

| 命令 | 用途 |
| --- | --- |
| `magterm serve [--addr] [--allow-remote] [--mcp-addr] [--web-addr] [--web] [--relay-addr]` | 启动网关 |
| `magterm install` / `reload` / `uninstall [--disconnect]` / `status` | 后台服务管理 |
| `magterm mcp` | stdio MCP 桥 |
| `magterm token` | 打印管理员令牌 |
| `magterm client add\|list\|edit\|revoke\|delete` | 管理 AI 客户端令牌 |
| `magterm workspace add\|edit\|delete\|list` | 管理工作区 |
| `magterm node add\|delete` / `nodes` | 管理 SSH 节点 / 查看节点 |
| `magterm join BUNDLE [--background] [--autostart]` / `leave` | 受控端加入或离开 |
| `magterm relay [--addr] [--cert --key \| --tls-state] [--dl-dir]` | 运行盲中继 |
| `magterm permissions [--request] [--open 项]` | 查看或申请 macOS 系统授权 |
| `magterm exec` / `shell` / `start` / `session` / `jobs` / `io` | 不经 AI，直接用命令行调用同一组原语 |
| `magterm storage [--offline \| --prune-updates]` | 存储清单与安全回收升级缓存 |
| `magterm dashboard` / `desktop [--tray]` | 控制台与桌面窗口、托盘 |
| `magterm capability-mine` / `update-diagnostics` | 能力挖掘与升级诊断 |

## 端口与目录

| 项 | 默认值 |
| --- | --- |
| 网关 HTTP API 与 `/mcp` | `127.0.0.1:18780` |
| 受限 MCP 入口 | `:18781` |
| 网页控制台（`--web`） | `127.0.0.1:18782` |
| 内置回连（`--relay-addr`） | 自定，例如 `:18444` |
| 独立中继（`magterm relay`） | `127.0.0.1:18443` |
| 数据目录 | `~/.magterm`，用 `MAGTERM_HOME` 覆盖 |

## 开发者

纯 Go，`CGO_ENABLED=0` 单二进制；直接依赖只有 `purego`（系统 SQLite 和原生遥测）与 `golang.org/x/sys`。

| 命令 | 用途 |
| --- | --- |
| `make build` / `make app` | 构建二进制 / macOS 应用包 |
| `make install` / `make upgrade` | 本机安装 / 构建后重载网关，不等于发版 |
| `make hooks` | 安装 Git hooks，新克隆必须执行 |
| `make fast` | 暂存区空白、格式、过程产物检查，提交前自动执行 |
| `make check` | 构建、静态检查、格式、前端语法、提交规则测试 |
| `make test` | Go 全量测试 |
| `make verify` | 发版前全量验收，含冒烟与浏览器回归 |
| `make release-plan` / `make release VERSION=X.Y.Z` | 生成发版说明 / 校验 CI 后签名发版 |
| `make issue-close-release VERSION=X.Y.Z` | 发版后补做待发版事项的校验与关单 |

目录：`cmd/`（`magterm`、`magterm-agent`、`magterm-relay`）· `internal/`（`engine` 内核、`gateway` 入口与能力、`mcp`、`endpoint` 受控端、`relay` 与 `tunnel` 传输、`ptycore`、`tcc`、`update` 等）· `plugins/` · `scripts/` · `site/`。

协作规范见 [AGENTS.md](AGENTS.md)，发版见 [发布规范](docs/releases/README.md)。

## 文档

| 文档 | 内容 |
| --- | --- |
| [design.md](docs/design.md) | 产品设计与执行契约 |
| [roadmap.md](docs/roadmap.md) | 演进路线、不变量、确定不做的事 |
| [collab-design.md](docs/collab-design.md) | 多 AI 协同与顺风捎话 |
| [issues.md](docs/issues.md) | Issues 使用与迁移 |
| [online-upgrade.md](docs/online-upgrade.md) | 在线升级与运行连续性 |
| [ax-observation.md](docs/ax-observation.md) | AI 使用摩擦的观测与回读 |
| [adaptive-disclosure.md](docs/adaptive-disclosure.md) | 能力无限扩展时入口如何保持简单 |
| [crystal-architecture.md](docs/crystal-architecture.md) | 架构层次与一票否决门禁 |
| [plan.md](docs/plan.md) | 未完成的待办 |

## 许可证

MIT，见 [LICENSE](LICENSE)。

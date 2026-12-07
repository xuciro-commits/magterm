# Magterm

AI 的执行网关。任何 MCP 客户端用同一组五个工具，就能在你的电脑、SSH 主机和 NAT 后面的机器上执行真实命令；你随时可以暂停、停止、批复和捎话。

[产品主页](https://xuciro-commits.github.io/magterm/) · [下载](https://github.com/xuciro-commits/magterm/releases/latest) · [产品设计](docs/design.md) · [路线与边界](docs/roadmap.md)

## 怎么读这份文档

产品迭代很快，所以内容分两层，请区别对待：

- **稳定契约**：内核已经收敛，换版本不会变。可以直接依赖，写进你的脚本和提示词。
- **当前默认**：数字、端口、参数、界面入口、能力清单。会变，每处都标了「以 X 为准」，X 是唯一的事实来源。这里不抄第二份。

## 稳定契约

| 契约 | 内容 |
| --- | --- |
| 工具面固定 | 只有 `exec` `session` `io` `jobs` `nodes` 五个原语。新能力一律走 `exec(capability, operation, arguments)`，用目录发现，不会出现第六个工具 |
| 返回不等于完成 | 长命令会让出，返回任务 ID 和游标；用 `io` 按游标续读，用 `jobs` 查状态 |
| 副作用语义 | `effect: none` 是确定没执行；`effect: unknown` 是可能已执行，**不要重放** |
| 真实环境 | 真实登录环境、独立 `stdout` / `stderr`、退出码、信号、持久 PTY、二进制无损 |
| 每次调用重验授权 | 投递、续读、取消、连接复用都会重新核验，转发到二级网关也不提权 |
| 身份靠 `handle` | 首次调用带 `task`，网关发回 `handle=ch_...`；之后原样带回，多开的对话才不会混 |
| 控制权在你 | 连接必须认证；通过后命令静默执行，不逐条弹窗；你用暂停、停止和手机来掌控 |
| 手机只看护 | 手机能暂停、停止、批复、捎话，**不能**执行任意命令 |
| 状态在本机 | SQLite 是唯一权威状态；单个 Go 二进制，`CGO_ENABLED=0` |

## 架构

```text
AI 客户端（MCP stdio / HTTP / CLI）
      │  exec · session · io · jobs · nodes
      ▼
   网关（常驻在你的电脑）：身份与授权 → 任务 · 连接 · 流控 → SQLite
      │  能力目录（动态，用 catalog 查询）
      ├─ 本机
      ├─ SSH / Reliable SSH
      ├─ 受控端（直连，或经加密盲中继穿过 NAT）
      └─ 脚本端（Python / Node，装不了二进制时用）

你：桌面控制台 · 托盘 · 手机（扫码配对）
```

三个实体：**Agent、网关、设备**。执行位置、传输路径和能力类型互不绑定，换一个不影响另外两个。

## 上手

**1. 安装。** 到 [Releases](https://github.com/xuciro-commits/magterm/releases/latest) 下载对应平台的包，资产名以该页面为准。装好后用 `magterm install` 注册后台服务（macOS 应用包直接打开即可）。

**2. 接入 AI 客户端。** stdio 方式是多数 MCP 客户端通用的写法：

```json
{ "mcpServers": { "magterm": { "command": "<magterm 可执行文件路径>", "args": ["mcp"] } } }
```

HTTP 方式连网关的 `/mcp`，带 `Authorization: Bearer <客户端令牌>`。给每个 AI 单独发一个客户端令牌：控制台里创建，或 `magterm client add`。

**3. 跑第一条命令。**

```text
exec(command="uname -a", cwd="/path/to/project", task="一句话说明在做什么", done="完成标准")
```

**4. 加一台远程机器。** 按对方条件选：

| 对方情况 | 做法 |
| --- | --- |
| 有 SSH | `magterm node add`，对方什么都不用装 |
| 在 NAT 后或没有入站 SSH | 控制台生成连接命令，在对方机器上执行 |
| 什么都装不了 | 控制台提供纯标准库的 Python / Node 脚本 |

然后 `exec(node="名字", command="...")`，用 `nodes()` 看在线状态和链路。

**5. 手机看护。** 在控制台生成配对二维码，用手机系统相机扫。需要先配置公网中继或开启内置回连，否则不会出二维码。

## 最常用的调用

| 要做什么 | 调用 |
| --- | --- |
| 跑命令 | `exec(command=..., cwd=..., task=...)` |
| 续读长任务 | `io(id=任务ID, cursor=上次的 next_cursor)` |
| 看有什么在跑 | `jobs()` |
| 持续交互的 Shell | `session(action="open")`，再用 `io` 读写 |
| 去别的机器 | `exec(node="名字", command=...)` |
| 看有哪些机器和能力 | `nodes()` |
| 查一个能力怎么用 | `exec(capability="catalog", operation="search", arguments={"query":"..."})` |
| 请主人确认或输入 | `exec(capability="human", operation="ask", arguments={"prompt":"..."})` |

能力有哪些、参数怎么写，**以 `catalog` 查询结果为准**，不看文档。常见的有协同 `collab`、本地 Issues `issue`、人工介入 `human`、桌面和浏览器，以及你在控制台挂上的外部 MCP。

## 提醒

**长期成立**

1. 拿到任务 ID 就用 `io` 续读，别当成已经跑完。
2. 看到 `effect: unknown`，先查状态再决定，别盲目重试。
3. 每次调用带回 `handle`。
4. 管理员令牌不要给 AI。`magterm token` 输出的是管理员令牌，AI 用各自的客户端令牌，权限和可达节点可以单独限制。
5. 执行记录里可能有敏感内容，仅管理员可读；环境变量、stdin 和能力参数不进调用记录。
6. macOS 的辅助功能、屏幕录制、完全磁盘访问只能人在设备前点，无法远程授予。授权后仍显示未就绪，通常要重启对应进程。
7. macOS 授权绑定签名身份。换证书会丢授权，社区版升级要保持同一证书。
8. 升级不会自动安装，也不会自动重放结果未知的调用。

**当前默认（会变，以括号里的来源为准）**

- 调用明细只存在内存，重启即清空；保留条数见 [design.md §6](docs/design.md)。
- 网关默认只监听本机；默认地址和端口看 `magterm help`。`magterm status` 只报版本与健康，不报监听地址。
- 长命令让出的秒数、现场交互的等待上限，见 [design.md §3 与 §7](docs/design.md)。

## 以什么为准

| 想知道 | 看哪里 |
| --- | --- |
| 命令、参数、默认端口 | `magterm help` |
| 网关当前状态与版本 | `magterm status` |
| 当前有哪些能力、怎么调 | `catalog` 的 `search` 与 `describe` |
| 有哪些机器、链路是否健康 | `nodes()` |
| 手机权限、系统授权的实际状态 | `magterm permissions` |
| 控制台有哪些入口 | 控制台本身 |
| 能下载什么 | Releases 页面 |
| 构建与验收命令 | `Makefile` |
| 设计为什么这样 | [design.md](docs/design.md) |
| 哪些事确定不做 | [roadmap.md](docs/roadmap.md) |

## 开发者

纯 Go，单二进制，直接依赖只有 `purego` 和 `golang.org/x/sys`。

- 日常：`make check`（构建、静态检查、格式、前端语法、提交规则）；全量测试 `make test`；发版前 `make verify`。
- 新克隆先 `make hooks`。
- `make upgrade` 只在本机构建并重载网关，不等于发版。
- 发版 `make release VERSION=X.Y.Z`，规范见 [发布规范](docs/releases/README.md)。
- 协作规范见 [AGENTS.md](AGENTS.md)。

目录大意：`cmd/` 入口 · `internal/engine` 内核 · `internal/gateway` 对外入口与能力 · `internal/endpoint` 受控端 · `internal/relay` 与 `internal/tunnel` 传输 · `plugins/` 控制台插件。目录会随重构变动，具体以仓库为准。

## 文档

| 文档 | 内容 |
| --- | --- |
| [design.md](docs/design.md) | 产品设计与执行契约 |
| [roadmap.md](docs/roadmap.md) | 路线、不变量、确定不做的事 |
| [collab-design.md](docs/collab-design.md) | 多 AI 协同与顺风捎话 |
| [issues.md](docs/issues.md) | 本地 Issues |
| [online-upgrade.md](docs/online-upgrade.md) | 在线升级 |
| [plan.md](docs/plan.md) | 未完成的待办 |

其余设计文档在 `docs/` 下，按文件名查找。

## 许可证

MIT，见 [LICENSE](LICENSE)。

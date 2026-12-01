<div align="center">

<img src="internal/gateway/web/favicon.svg" width="68" height="68" alt="Magterm Emblem" />

# Magterm

> **「鸢飞戾天，鱼跃于渊。」** ——《诗经·大雅·旱麓》
>
> *智能在云端推演万象，而真正的创造，终究要落回本机与远端真实的终端里。*

**面向 AI 的通用执行资源网关（Universal Execution Gateway for AI）**

[![Latest Release](https://img.shields.io/github/v/release/xuciro-commits/magterm?style=flat-square&label=%E6%9C%80%E6%96%B0%E5%8F%91%E8%A1%8C%E7%89%88&color=8f341e)](https://github.com/xuciro-commits/magterm/releases/latest)
[![Product Page](https://img.shields.io/badge/%E4%BA%A7%E5%93%81%E4%B8%BB%E9%A1%B5-GitHub%20Pages-265942?style=flat-square)](https://xuciro-commits.github.io/magterm/)
[![CI](https://img.shields.io/github/actions/workflow/status/xuciro-commits/magterm/ci.yml?branch=main&style=flat-square&label=CI)](https://github.com/xuciro-commits/magterm/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-4b4338?style=flat-square)](LICENSE)

[**访问在线产品主页**](https://xuciro-commits.github.io/magterm/) · [**下载最新安装包 (Release)**](https://github.com/xuciro-commits/magterm/releases/latest) · [**架构设计**](docs/design.md) · [**演进路线**](docs/roadmap.md) · [**问题反馈**](https://github.com/xuciro-commits/magterm/issues)

</div>

## 为什么叫 Magterm？

**Magterm = Magpie（喜鹊搭桥）+ Terminal（真实终端）**。

今天我们往往同时使用 Claude Desktop、Claude Code、Gemini、ChatGPT、Cursor 与 Codex。如果让每个客户端各自折腾本地命令插件、各自维护一堆后台 MCP 子进程、各自配一遍 SSH 远端机器，不仅配置支离破碎，内存与上下文也会迅速膨胀。

**Magterm 的理念极度克制**：

1. **不为命令行工具重造胶水封装**：AI 本就精通原生 Unix / Shell，Magterm 只提供 `exec · session · io · jobs · nodes` 五个正交执行原语，完整保留真实登录环境、独立 `stdout/stderr`、退出码、信号控制与持久化 PTY 伪终端。
2. **只留三个用户心智视图**：把复杂性全部收敛在网关内部，日常使用只需要理解 **「智能体 · 终端 · 资源库」** 三个页面。
3. **权限由用户决定**：默认 Auto 静默仅在已授权范围内生效。节点、资源、目录、OS 权限独立控制，不依赖提示词或假设目录限制就是沙箱。
4. **轻量、真实、可验证**：复用原生 Shell、PTY、OpenSSH、系统 SQLite 与原生 AppKit/WKWebView；分发体积和内存以候选实测为准。

Magterm 是个人 AI 执行网关。本机、免装 SSH 与远端网关转发均保留；企业版的组织治理与统一资源网络不在本项目维护。

## 界面实拍与动态演示

> 完整交互式预览与实机录屏（[查看高清 MP4 演示视频](site/assets/magterm-demo.mp4)）亦可直接访问 [**Magterm 产品主页**](https://xuciro-commits.github.io/magterm/)。

<div align="center">
  <img src="site/assets/magterm-demo.gif" width="900" alt="Magterm 控制台三视图动态演示" />
</div>

| 1 · 智能体零心智接入 | 2 · 本机与免装 SSH 终端 | 3 · 共享 MCP 与 Skills 资源库 |
| :---: | :---: | :---: |
| <img src="site/assets/ui-agents.png" alt="智能体视图" /> | <img src="site/assets/ui-terminals.png" alt="终端视图" /> | <img src="site/assets/ui-library.png" alt="资源库视图" /> |
| 自动发现客户端，拨动开关即写入独立令牌，新接入关闭时按三态安全还原；历史无记录或冲突时保留宿主配置 | 本机与远端 SSH 使用统一授权入口，复用 `ControlMaster` 长连接与断网续跑 | 集中托管 `stdio`、`HTTP` 与远端 `SSH` MCP 服务及 `SKILL.md` 技能包 |

## 下载与快速安装

所有预编译制品均由 GitHub Actions 自动构建并附带 `SHA256SUMS.txt` 校验清单（v1.0.12 起另附独立签名 `SHA256SUMS.sig`）（`site/` 静态产品页仅用于 GitHub Pages 独立部署，**绝不打包进软件二进制或 `.app` 包体**）：

| 平台与架构 | 最新 Release 直链 | 说明 |
| :--- | :--- | :--- |
| **macOS Apple Silicon (`arm64`)** | [**下载 `Magterm-macos-arm64.zip`**](https://github.com/xuciro-commits/magterm/releases/latest/download/Magterm-macos-arm64.zip) | 原生菜单栏托盘 + 控制台 `.app` 应用包 |
| **macOS CLI (`arm64` / `x86_64`)** | [`magterm-darwin-arm64.tar.gz`](https://github.com/xuciro-commits/magterm/releases/latest/download/magterm-darwin-arm64.tar.gz) · [`magterm-darwin-amd64.tar.gz`](https://github.com/xuciro-commits/magterm/releases/latest/download/magterm-darwin-amd64.tar.gz) | 命令行与后台守护进程单文件二进制 |
| **Linux (`x86_64` / `arm64`)** | [`magterm-linux-amd64.tar.gz`](https://github.com/xuciro-commits/magterm/releases/latest/download/magterm-linux-amd64.tar.gz) · [`magterm-linux-arm64.tar.gz`](https://github.com/xuciro-commits/magterm/releases/latest/download/magterm-linux-arm64.tar.gz) | 服务端与开发机单二进制（依赖系统 `libsqlite3.so`） |

### 从源码编译安装

```sh
git clone https://github.com/xuciro-commits/magterm.git
cd magterm
make install          # 首次安装；已有服务则原位重载并验证版本与契约
make upgrade          # 构建、安装新制品并重载已有 macOS 服务（无需卸载）
./bin/magterm desktop # 打开原生菜单栏与管理控制台
```

常用命令行速查：

```sh
magterm status                                            # 检查本机网关健康状态
magterm reload                                            # 已安装服务原位重载，验证实际版本与契约
magterm node add studio dev@mac-studio --mode reliable_ssh # 免装远端服务一键挂载 SSH 节点
magterm desktop --tray                                    # 仅启动轻量菜单栏飞鹊图标
magterm dashboard                                         # 在系统浏览器中打开 Web 控制台
```

## 停止与解除接入

macOS：先在控制台结束任务、会话，再执行 `magterm uninstall --disconnect`，通过原有授权接口撤销网关客户端、停止受管隧道、恢复能够安全恢复的宿主配置并卸载 LaunchAgent。用户已修改的配置冲突会保留并提示；保留数据与审计。仅停止安装服务可使用 `magterm uninstall`，不解除客户端授权；MCP 不会自动重新安装。关闭桌面应用后可手动删除 App 和自身 CLI 链接；如需保留历史，不删除数据目录。未通过 LaunchAgent 启动的手工 serve 由原启动方或进程管理器停止。Linux 使用现有进程管理器。

终端卡片支持按需遥测，实际指标缺失则显示未知。直接 sudo 开关仅在目标 OS 已允许非交互 sudo 时启用；不接收或保存管理员密码，不限制任意 Shell 的所有提权路径，也不是 OS 沙箱。

## 核心架构与五个执行原语

现有执行架构：

```text
AI Client      ChatGPT / Gemini / Claude / Codex
                        | MCP Protocol 1.0
Magterm        exec / session / io / jobs / nodes
                        | Local / SSH / Reliable SSH / 远端网关
Terminal       Shell / Agent Browser / Cua Driver / MCP / Skills
```

优先免装 SSH；无法直接 SSH 时保留已授权的远端网关、SSH 转发和既有网络路径。详见 [产品设计](docs/design.md)、[网关路由](docs/gateway-routing.md)、[研发路线](docs/roadmap.md)。

| 原语 | 语义对标 | 能力说明 |
| :--- | :--- | :--- |
| **`exec`** | `ssh node "cmd"` | 单次执行原生登录 Shell 或白名单 `argv`；默认 `15s` 自动平滑让出（避开宿主 25s–30s 超时断连），支持 `request_id` 幂等去重、`background` 后台运行、共享 MCP 调用，以及 `encoding="image\|audio\|resource\|json"` 最高 4 MiB 原生多模态返回 |
| **`session`** | `ssh -tt node` | 管理本机或免装 SSH 远端节点的跨轮次持久化 Shell / PTY 伪终端会话（`open / exec / resize / list / close`），完整保留 `cd`、`export`、REPL 与作业状态 |
| **`io`** | `read / write / kill` | 在输出缓冲保留时按字节偏移 `cursor` 续读 `stdout/stderr`、写入文本或 Base64 `stdin`、关闭 `EOF` 或发送 `SIGINT / SIGTERM / SIGKILL` 信号 |
| **`jobs`** | `jobs -l` | 只读查询当前活跃或近期完成的持久会话与后台进程状态 |
| **`nodes`** | 节点与资源按需发现 | 列出可用计算节点及复用延迟；按需检索共享 MCP 工具摘要（`mcp/list · mcp/tools · mcp/describe`）与已分配的 `Skills` 技能文件，避免全量工具塞满模型上下文 |

### 内置工具与渐进式发现

Agent Browser 和 Cua Driver 都在本机内置工具入口中显示真实安装与版本状态。浏览器复用上游 CLI，不打包 Chrome，不新增顶层 MCP 工具。通过资源库按需分配内置 agent-browser Skill；已授权 Shell 的客户端也可从默认 nodes() 发现浏览器程序，并执行 `agent-browser skills get core` 获取版本匹配的指南。

标准客户端通过 Skills Extension 的 skills/list、skills/get、resources/read 按需加载；旧客户端通过 nodes(action=skills/list|skills/get|skills/read) 访问同一资源。参数受限的客户端调用 nodes() 可看到授权能力、已分配 Skill 和 MCP 服务的有限摘要；不自动读取正文、不启动 MCP 子进程。共享 MCP 仍按服务、工具摘要、单项 Schema 逐层读取。宿主若不暴露 action/URI 参数或标准扩展，只能使用摘要与已授权的原生 CLI，不能声称任意资源读取可用。

### 共享 MCP 长任务

共享 MCP 使用原有 exec / io / jobs：`exec(capability=ID,operation=NAME,arguments={...},background=true,request_id=...)` 返回任务 ID；`io(id=ID,cursor=0)` 等待并读取完整原生结果；`io(id=ID,signal=SIGINT)` 请求取消。默认同步等待至多 15 秒后让出，缺省执行期限 600 秒，后台或 timeout_s=0 无显式期限。网关重启不重放未完成 RPC，取消不是远端业务回滚。资源详情可先停用再编辑 cwd/env 或 HTTP Bearer，编辑后重新授权。原任务列表同时展示 RPC 与进程任务，RPC 详情显示原生结果及取消入口，不模拟终端输出流。OAuth 支持已注册 public client：停用 HTTP MCP 后配置可信 issuer、client ID 与 scope，注册页面展示的本机回调 URI，浏览器授权后再启用和分配。验证标准资源与授权服务器元数据、PKCE S256；自动刷新，401 不重放 RPC。解除仅删除本地凭据与分配，服务端授权须另行撤销。动态注册、client secret、非标准元数据与宿主专用鉴权迁移尚待完善。

### 主动发现资源

资源库中的「发现资源」可选择本机或已配置 Native SSH 终端，以及 Claude、Codex、Gemini CLI、Cursor、VS Code 或项目目录等来源。扫描只读，预览后选择导入；同一来源重复导入去重，源变化可显式审阅更新并清除旧分配，导入默认关闭且不自动授权。主干已支持 Skills 历史快照和 MCP 配置结构安全回退，正式版支持范围以 Release 为准。技能保留文件清单与来源，开发工具原地使用。已支持字面量环境变量、明确的项目工作目录及 Codex env 子表；未解析变量、宿主专用鉴权或不支持的配置仍标记不可导入。Codex 当前支持常见 TOML 子集，不读取 Gemini Desktop 私有数据库。已通过隔离的真实 SSH 传输与导入测试，实际用户远端环境待验收。

### 稳定协议与升级

五个核心工具遵循独立 **Protocol 1.0**；普通产品升级、共享 MCP / Skills 与节点变化不修改公开工具目录。CI 锁定两种审批模式的真实工具列表。通过 `nodes(action=protocol)`（或默认 `nodes`）检查协议版本与目录指纹，管理端连接证据区可对比桥接观测和预期目录。桥接目录一致不代表宿主已更新缓存。仅在公开契约确实变更或宿主仍持有旧目录时，才需要宿主刷新。支持推送的 MCP 连接在真实目录变更时发送标准通知；无状态 HTTP 不声明推送能力。

## 双层免装 SSH 与共享 MCP / Skills

- **远端零预装**：只要本机能通过 OpenSSH 登录目标主机（Mac mini、Linux GPU 服务器、边缘设备），远端无需安装任何 Agent 或配置令牌。
  - **Native SSH (`ssh`)**：复用 `ControlMaster` 长连接，跨机持久会话复用延迟取决于实际网络。
  - **Reliable SSH (`reliable_ssh`)**：按需在远端拉起零依赖 POSIX 监督组，即使笔记本合盖或网络闪断，远端构建依然继续运行，在监督器存活及缓冲保留时按游标续读输出；未知状态与缺失字节明确报告。
- **统一 MCP 与 Skills 资源库**：支持本地 `stdio`、远程 `Streamable HTTP`（含可选 Bearer 鉴权）与跨机 `SSH stdio` 三种连接适配器，以及标准 MCP Skills 扩展（含 SHA-256 文件完整性清单），按智能体精细勾选分配，空闲会话到期自动回收。

## 历史体积与常驻内存测量（macOS arm64 · Go 1.27）

以下为旧版历史测量，不代表当前候选或所有设备，发布时需重新实测。

| 指标 | 实测数值 | 工程实现手段 |
| :--- | :--- | :--- |
| **Release `.zip` 分发包** | **3.39 MiB** | 零 CGO + 剥离调试符号 + 精简矢量图标渲染（解压 `.app` 仅 **8.30 MiB**） |
| **`magterm serve` 核心常驻** | **8.36 MiB** | `purego` 零拷贝绑定系统共享缓存 `libsqlite3` + 低内存 PRAGMA |
| **单个 `magterm mcp` 桥接** | **4.59 MiB** | 零外部依赖内置 MCP 协议内核 + 分角色软内存配额 |
| **主窗口关闭后 UI 内存** | **0 MB** | 托盘与 WebKit 进程物理隔离，关窗即退、后台隐藏满 2 分钟自动回收 |
| **CLI 冷启动耗时** | **8.57 ms** | 移除运行期反射 SDK 与全局正则自动机初始化 |

## 版本与正式发布

研发提交与发布解耦。日常提交不升版，获准发布后统一执行：

```sh
make release-plan VERSION=0.8.10  # 示例：审阅变更，准备中文说明
make release VERSION=0.8.10       # 说明和版本准备提交已同步，CI 通过后打 Tag
```

不手动绕过发版入口创建 Tag。Release 绑定候选 SHA、双平台 CI、签名与校验、完整草稿制品后公开；客户端保留六小时后台检查、打开与手动检查，支持累计说明和更新历史（新流程首次正式发版仍待验收）。详细规则见 [正式发布](docs/releases/README.md) 与 [在线升级](docs/online-upgrade.md)。

## 参与贡献与社区交流

非常欢迎提交 [Issue](https://github.com/xuciro-commits/magterm/issues) 反馈真实宿主兼容性问题、提出新客户端适配建议，或直接发起 Pull Request！提交前请在本地运行 `make check` 确保代码格式与静态检查通过。

## 作者与开源协议

- **作者**：许强 / Xu Qiang (**Ciro**) · GitHub [@xuciro-commits](https://github.com/xuciro-commits) · 邮箱 `ciroxu@icloud.com`
- **开源协议**：本项目采用对个人与商业使用最友好的 [**MIT License**](LICENSE) 开源协议，自由使用、修改与分发。

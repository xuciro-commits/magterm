# Magterm

**Universal Execution Gateway for AI · 面向个人的极速 AI 执行管家**

[**产品主页**](https://xuciro-commits.github.io/magterm/) · [**下载最新安装包**](https://github.com/xuciro-commits/magterm/releases/latest) · [**产品设计**](docs/design.md) · [**协同对讲设计**](docs/collab-design.md) · [**路线与验收**](docs/roadmap.md)

大脑归大模型，肌肉归 Magterm。通过 `exec · session · io · jobs · nodes` 五个正交原语，让任何 MCP 客户端零摩擦触达你的本机、免装 SSH 主机与跨 NAT 私网设备，同时用手机锁屏通知与通俗直观的五栏控制台随时握紧操作主导权。

## 架构与原则

- **五个正交原语**：完整保留真实登录环境、独立 `stdout/stderr`、退出码、信号、持久化 PTY、15s 平滑游标让出（规避宿主 25s RPC 超时）与跨重启 `waiting_for_human` 人工介入续接。
- **共享低耗内核**：`CGO_ENABLED=0` 单二进制，仅依赖 `purego`（直连系统 SQLite 与原生 `proc_pidinfo` / `IOKit` 遥测）与 `golang.org/x/sys`；认证连接池化复用、SSE 增量投影免轮询，空闲安静零采样，窗口隐藏自动回收内存。
- **所有地方都能到**：本机直跑、免装 OpenSSH 直连、150ms 局域网/组网直连抢跑与零状态 443 盲中继（内层 Ed25519 TLS 1.3 端到端加密），以及受限环境 Python / Node / Shell 零二进制纯脚本接入。
- **刀柄认主，刀刃锋利**：独立客户端口令 + 跨网双向公钥指纹钉死；验明身份后静默高效执行，配合顶栏/托盘一键暂停与停止任务、物理键鼠 5 秒自动避让、经公网中继的手机扫码免密随身遥控（`/m/{ingress}/` 独立设备会话 + iOS 添加到主屏幕跨沙盒自动续接 + RFC 8291 端到端加密锁屏通知）及 `.localhost` 隔离网页预览。

## 五个执行原语

| 原语 | 职责 |
| --- | --- |
| `exec` | 执行原生 Shell 命令、程序或内置/共享能力（CUA 桌面操控、浏览器、人工确认、`collab` 多智能体协同对讲、Glass 画面接管）；支持无损二进制直出、顺风口信提前唤醒与自动让出续读 |
| `session` | 管理持久化交互式 Shell / PTY 会话、窗口尺寸与生命周期 |
| `io` | 按字节游标续读输出、写入输入、发送 EOF 与系统信号，或领回异步任务与人工批复结果 |
| `jobs` | 统一查询活跃与历史进程任务、持久会话及异步能力调用状态 |
| `nodes` | 发现计算节点路径健康，以及按需挂载的外部插件（MCP）、操作技能与系统桌面能力 |

## 顺风捎话与多智能体协同对讲

- **免中断顺风捎话（零字节流污染）**：在电脑控制台「命令与终端」或手机随身遥控页点任意在岗 AI 工牌即可「捎句话」；口信仅注入下一条纯文本工具返回的网关信封首行（`[magterm.mail]`），绝不写入子进程 `stdin/stdout/stderr`、绝不改变 `io` 字节游标偏移，若目标工位正挂起等待长任务输出则 0.1 秒内立即唤醒返回且不中断后台进程。
- **三层工位隔离与同伴协作（`capability: "collab"`）**：通过 `stdio` 实例头与无状态 HMAC `Mcp-Session-Id` 自动将同一 AI 客户端下的并发对话拆分为独立工位（如 `chatgpt#1`、`chatgpt#2`），提供 `checkin` 角色与文件软声明、同目录防撞雷达（`[magterm.radar]`）、两阶段隐式 ACK 防丢信及 8 跳防客套熔断。

## Issues

本地原生 Issue 管理，统一原 Memo / Inner Box、AI 反馈和自动安灯待审。桌面、手机和 AI 共用编号、标签、领取、评论与关闭流程；待发版事项关联修复提交和正式发布证据。详见 [Issues 使用与迁移](docs/issues.md)。

## 本地存储治理与技能包管理

- **存储清单与安全清理**：运行 `magterm storage` 查看当前守护进程的只读存储分类统计与旧版升级缓存候选；`magterm storage --offline` 在不启动服务、不打开 SQLite 的情况下离线估算。执行 `magterm storage --prune-updates` 可安全回收无活跃引用且超过 24 小时的历史升级包缓存（保留当前版本、安装回滚备份与最近两个历史版本，绝不触碰任务日志、数据库、凭据与用户配置）。
- **本机技能包同步与整包分配**：控制台「扩展与系统 → 操作技能」置顶展示官方内置中文技能，并按安装来源自动聚合本机 `~/.agents`、`~/.claude`、`~/.codex` 中的技能包（兼容 `.skill-lock.json` 仓库与版本归属）。在服务启动、打开技能页或点击扫描按钮时按需节流同步；同源更新自动保留启用开关与 AI 分配关系，原文件卸载后保留安全副本供用户确认清理。

## 研发与验收

| 命令 | 用途 |
| --- | --- |
| `make check` | Go 构建、静态检查、格式、前端 JS 语法与门禁单测 |
| `make test` | Go 全量测试 |
| `make verify` | 全量构建、多端点冒烟与真实浏览器端到端回归 |
| `make release VERSION=X.Y.Z` | 校验主干双平台 CI 后推送不可变标签并触发社区签名发版 |

## 许可证

MIT，见 [LICENSE](LICENSE)。

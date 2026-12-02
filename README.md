# Magterm

**Universal Execution Gateway for AI · 面向智能体的极速执行肌肉**

[**产品主页**](https://xuciro-commits.github.io/magterm/) · [**下载最新安装包**](https://github.com/xuciro-commits/magterm/releases/latest) · [**产品设计**](docs/design.md) · [**路线与验收**](docs/roadmap.md)

大脑归大模型，肌肉归 Magterm。通过 'exec · session · io · jobs · nodes' 五个正交原语，让任何 MCP 客户端零摩擦触达你的本机、免装 SSH 主机与跨 NAT 私网设备。

## 架构与原则

- **五个正交原语**：完整保留真实登录环境、独立 'stdout/stderr'、退出码、信号、持久化 PTY 与 15s 平滑游标让出（规避宿主 25s RPC 超时）。
- **极致精简内核**：'CGO_ENABLED=0' 单二进制，仅依赖 'purego'（直连系统 SQLite）与 'golang.org/x/sys'，毫秒级冷启动，窗口关闭即刻零内存驻留。
- **所有地方都能到**：本机直跑、免装 OpenSSH 直连、跨双端 NAT 端到端加密（Ed25519 TLS 1.3）443 盲中继，以及受限环境零二进制脚本接入。
- **刀柄认主，刀刃无阻**：本地独立令牌 + 跨网双向公钥指纹钉死；验明身份后零弹窗说教、零伪沙箱拦截。

## 五个执行原语

| 原语 | 职责 |
| --- | --- |
| 'exec' | 执行原生 Shell 命令、程序或共享工具；支持无损二进制/图片直出与自动让出续读 |
| 'session' | 管理持久化交互式 Shell / PTY 会话、窗口尺寸与生命周期 |
| 'io' | 按字节游标续读输出、写入输入、发送 EOF 与系统信号 |
| 'jobs' | 查询活跃与历史执行任务及会话状态 |
| 'nodes' | 发现计算节点及按需挂载的 MCP / Skills / 桌面与浏览器能力 |

## 研发与验收

| 命令 | 用途 |
| --- | --- |
| 'make check' | Go 构建、静态检查、格式、前端 JS 语法与脚本单测 |
| 'make test' | Go 全量测试 |
| 'make verify' | 全量构建与端到端回归 |

## 许可证

MIT，见 [LICENSE](LICENSE)。


### 本地存储治理

`magterm storage` 查看当前守护进程的只读存储分类和旧更新缓存候选；`magterm storage --offline` 使用当前 CLI 版本离线估算，不打开 SQLite。确认后可由 owner 执行 `magterm storage --prune-updates`，仅清理无活跃引用且超过24小时的已知旧版本更新缓存，保留当前/未来版本和最近两个历史版本。任务记录、日志、幂等键、凭据、配置及回滚备份不属于清理范围。更新运行中拒绝清理；升级健康确认后保留一个安装回滚备份。文件逻辑字节与实际磁盘释放空间可能不同。

### 本机 Skill 技能包

工具箱的「操作技能」按安装来源分组；兼容 `~/.agents/.skill-lock.json` 中的仓库、提交版本和技能归属。启动时、每分钟及手动扫描时发现本机技能；同一来源的内容更新保留技能 ID、启用状态和 AI 分配关系，新成员继承整包的共同设置。搜索包名可展开整个包，也可逐项搜索。整包支持启停和分配，原始安装由本机安装器管理；原文件消失时保留并标记 Magterm 副本，可显式清理，不会删除原始文件。跨技能的相对资源 URI 仅在同包且双方均获授权时解析；脚本仍由其实际执行环境负责。

# Magterm 产品与架构总纲

本文是长期产品定位、边界与设计原则的权威来源。当前实现以代码、候选 SHA 与真实验收为准；下述 Unified Execution Fabric 是评审目标，不是已实现的 Relay。内部契约见 [Execution Contract v1](execution-contract.md)，主动接入见 [Relay RFC](relay-architecture.md)，交付状态见 [roadmap.md](roadmap.md)。

## 1. 产品定位

**Magterm — Universal Execution Gateway for AI（面向 AI 的通用执行资源网关）。**

Magterm 让用户在自己拥有或获准使用的真实计算环境中执行任意兼容 AI 的工作，不要求把模型、数据、工具和机器绑定到同一厂商。Agent 持有智能与决策；Gateway 持有身份、授权、发现、执行路由和审计；Terminal 持有真实 OS 进程与执行证据。

本轮架构方向称为 **Unified Execution Fabric（统一执行资源网络）**。当电脑、服务器、路由器、Android 手机与工业边缘终端（工业 PDA、AGV 车载机、摄像头网关）全部抽象为统一的执行节点后，大量碎片化的专用 App 可被「AI 编排 + 原子命令固化为 Skill/工具」直接替代。

- 尊重原生 Shell、PTY、字节流、退出码、信号、任务和断线恢复，不假装机器共享文件系统、账户或桌面。
- 不做聊天宿主、推理网关、IDE、虚拟网络/VPN、通用远程桌面系统或大型计算调度器；不强制容器，也不要求 SSH 节点预装 Magterm。
- 单仓库、按角色构建，轻量优先，复用成熟 OS/网络标准；不为了零依赖牺牲安全。桌面与 Web 共用管理面，关闭窗口不影响后台执行。

## 2. 四层终态架构

```text
Intelligence      ChatGPT / Gemini / Claude / 其他 AI
                         | stable MCP Protocol 1.0
Gateway          Controller · Magterm
                 exec / session / io / jobs / nodes
                 Identity · Policy · Registry · Jobs · Resources · Audit
                         | Execution Contract v1
Access           Local backend | SSH backend | Endpoint backend (含 Android / 边缘端)
                 IPC            SSH / ADB     Relay / HTTPS
                         |
Execution        原生 Executor / 免装 SSH 监督器 / 轻量 Endpoint
                 电脑、服务器、路由器、容器、Android 手机/工业 PDA、AGV、边缘与集群节点
```

部署角色：Controller（AC，控制台）内嵌本机 Endpoint；独立 Endpoint 是轻量执行端（Unix 单二进制或极薄 Android 原生壳）；Relay 只承载不可信网络中的密文字节流，拥有易失路由状态但无持久业务权威。Local、SSH、Endpoint 是后端适配，Relay 是 Transport。保留现有兼容路径，不因目标架构删掉正在使用的能力。

五概念正交：Node 是稳定资源身份；Transport 是通信；Executor 是原生执行；Capability 是真实能力；Policy 是有效授权。身份不随接入方式变化；任务不能因换路由被重放。内部操作与 K1–K10 不变量以 [执行契约](execution-contract.md) 为准。

## 3. 用户无心智负担

| 主视图 | 用户关心什么 | 主要操作 |
| --- | --- | --- |
| 智能体 | 谁在使用 | 接入、连接证据、启停、授权、必要时重启 |
| 终端 | 在哪里执行 | 添加机器、邀请接入（规划）、按需遥测、目录范围、管理员权限开关 |
| 资源库 | 有什么能力 | MCP、Skills、Programs 的发现、启停、分配、版本、详情 |

Workspace 是路径/项目作用域，默认 `~`，不是节点或额外主导航。默认 Auto 静默是**授权后的执行体验**，不是授权方式；用户通过确定性控制面配置节点、路径、资源与 OS 权限。

- **长期自有设备**：首次显式信任控制台，以后单点管理；每个终端提供单一「管理员权限」开关（首次按需验密，之后随手开关）。
- **临时协助设备**：首次确认执行范围、期限、账户和退出方式，默认 2 小时、禁止提权、禁止自动授予所有智能体；`Ctrl+C` 或「结束协助」立即撤销。
- **Terminal Card**：只表达身份、连接/剩余期限、真实延迟、硬件摘要、按需遥测（打开页签采集一次 + 单卡刷新）、管理员权限与必要操作。不展示 NAT/心跳等网络黑话，不以绿色状态掩盖证据不足。

## 4. 接入、授权与安全

节点接入、智能体授权、资源授权、OS 权限是独立事件。**有效权限 = Controller Grant ∩ Endpoint Owner Policy ∩ OS 权限 ∩ 能力**。

- 完整 Shell 等价于 OS 账户权限；非 root 沙箱设备（如 Android 未 Root 终端）天然具备 OS 级最小权限边界，不虚构 `sudo` 能力。
- 本地宿主接入保持一键写入、三方冲突保护、回滚与手动兜底；不静默覆盖用户配置。
- 后台桌面操作优先 AX，不抢占鼠标；中继双向身份认证与端到端保密为硬边界，Relay 不具备执行权。

## 5. 统一资源模型

| 类型 | 本质 |
| --- | --- |
| MCP | 可调用结构化能力 |
| Skills | 工作方法及固化命令流（可将现场试通的设备命令一键固化复用） |
| Programs | 终端实际程序（含工业/移动设备的薄 CLI 硬件桥接） |

三层所有权：Agent 自有、网关共享、终端自有；项目横切。仅用户主动触发时扫描导入，默认关闭、不自动分配；终端资源只经已有权限与执行契约接入。

## 6. 稳定公开协议与现有基线复用

- **五原语锁定**：`exec / session / io / jobs / nodes` 保持 MCP Protocol 1.0；普通升级、节点/资源变化及内部契约重构不破坏公开 Schema。
- **复用已有稳定子系统**：后续接入新后端（含 Endpoint / Relay / Android）必须直接复用现有的任务与 RPC 生命周期、统一资源运行态（租约与版本历史）、可逆宿主接入与按需遥测，**绝不复制第二套任务、权限或资源模型**。具体实现细节以代码及对应子系统测试为准，不在总纲重复维护。

## 7. 工程、发布与升级

先收口当前修改形成可回退基线，再按阶段推进；第一阶段不动现有 SQLite `nodes` 表，不重写 Shell/PTY/ControlMaster/BusyBox 监督器。一个功能一个可独立验收提交，发布门禁见 [发布规范](releases/README.md)，在线不停机升级见 [在线升级](online-upgrade.md)。

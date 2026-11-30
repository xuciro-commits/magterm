# Magterm Relay · 主动接入 RFC

状态：联合评审候选，未实现。此文仅定义接入、中继与安全生命周期；整体架构见 [design.md](design.md)，执行契约见 [execution-contract.md](execution-contract.md)，顺序见 [roadmap.md](roadmap.md)。

## 1. 定位与边界

Relay 是 Unified Execution Fabric（统一执行资源网络）中的通信承载，不是独立产品或远控系统。现有 Local / SSH 无需改用 Relay；SSH 保持免安装。目标是让无公网入站条件、但能够访问受支持公网服务的设备，经所有者授权主动接入 Controller。Unix-like 优先（macOS、Linux、受支持 OpenWrt/BusyBox、容器、边缘设备）；Windows 后续单独评估，FreeBSD、Termux、MIPS 等以实际制品和能力验证为准。443 出站不保证 HTTP Upgrade、代理、认证或企业防火墙都允许；3 秒仅为已具备可信制品、网络可用时的接入性能目标。禁止承诺任意设备可接入或 100% 穿透。

| 部署角色 | 内部候选 | 对外名称 | 权威 |
| --- | --- | --- | --- |
| Controller（AC） | 现有 Magterm | 控制台 | 身份、授权、任务索引、资源、审计 |
| Relay | internal/relay、magterm relay | 中继节点 | 活跃连接与受限路由；无持久业务数据 |
| Endpoint | 原生 Executor + magterm join | 远程接入 / 临时协助 | 本地所有者政策、执行与退出证据 |

单仓库、按角色构建；Controller 内嵌 Endpoint，独立 Endpoint 不需要桌面 UI 或完整管理 DB；Relay 不依赖执行内核。体积、RSS、接入耗时由实测决定（旧 RFC 的 Relay <10 MB RSS、Endpoint <4 MB 制品仅作为待验证预算）。不为零依赖自研未经评审的密码协议；优先成熟标准与审计过的最小实现。

## 2. 四层架构与路由

```text
Intelligence      ChatGPT / Gemini / Claude / 其他兼容 AI
                             | MCP Protocol 1.0
Gateway          Controller: exec / session / io / jobs / nodes
                 Registry / Policy / Jobs / Resources / Audit
                             | Execution Contract v1
Access           Local backend | SSH backend | Endpoint backend
                     IPC        SSH channel    Relay transport
                             |
Execution        本机 OS / 远端 SSH OS / Endpoint Executor
                 PC、服务器、容器、NAS、边缘、工业计算环境
```

Local/SSH/Endpoint 是执行后端，Relay 是 Endpoint 的可替换承载，不是第四个执行器。控制端和执行端都可主动连接 Relay；Relay 不访问 OS，不解释命令、任务或资源。路由状态仅内存，重启需要重连；授权与历史不依赖 Relay。单一自建 Relay 首版，多 Relay 仅在真实需求出现后引入；更换路由不能自动迁移运行中任务。

## 3. 零心智操作

### 临时协助（默认两小时）

1. 控制台「终端 → 邀请接入」填写备注（可空）、选择临时/长期，默认临时；选定允许的智能体及操作范围（沿用安全默认，不自动全选），复制一条经验证的接入指令。
2. 被协助者在本地终端启动经可信渠道验证的 Endpoint，先显示控制方身份、有效期、执行账户与范围、无后台服务、管理员权限限制、停止方式；明确确认后才消费邀请并接入。便捷入口不能等价于不经确认执行来自 Relay 的脚本。
3. 控制端出现卡片：待接入、在线、等待重连、已结束。接入成功不自动向所有 AI 开放；可在邀请时一次明确授权，双方确认同一范围后立即可用。
4. 对方 Ctrl+C 或控制端「结束协助」触发撤销；即刻阻止新接受，以 Endpoint 本地截止时间/短期续租作断网兜底，终止受管理进程组并清理自有临时文件。网络分区时不能保证远端立即收到撤销；清理与退出分别记录确认/未知。保留任务审计，不保证用户数据、命令副作用、OS 日志及脱离进程组的进程零残留。

### 自有长期设备

选择长期托管、显式确认信任 Controller、是否安装常驻服务和运行账户。后续由控制台统一操作，不要求每次两边配置；本地硬上限及撤销依然生效。断网可自动重连，删除接入撤销独立身份凭据，卸载另行明确确认。不得将临时模式静默升级为后台服务。

## 4. 信息呈现

不增加主视图，终端页增加邀请入口及同一 Terminal Card。卡片只展示名称、在线/等待重连/到期、临时剩余时间、选定接入方式及端到端延迟（不可测显示未知）、硬件摘要和按需遥测（有样本时间）、管理员权限可用/禁止/关闭、结束协助。详情才展示协议、路由、连接代次、实际能力及错误证据。Relay RTT 不等同于端到端延迟；CPU/内存/显存/磁盘不能采集时不显示虚构 0。临时节点终止后从活动列表移除，历史在运行观测保留。管理员权限首版临时模式不可开启；若无法保证 OS 执行域的限制则阻止严格临时协助。长期设备使用现有单点权限开关及验证流程。统一 UI 不代表能力完全相同。

## 5. 信任与授权

- Relay 是不可信数据通道：可丢包、阻断、重排或观察路由标识、连接时间、流量长度；不得看到应用内容明文或持有 Controller/Endpoint 私钥，不允许签发执行授权或替换对端身份。可用性与流量分析不在保密保证内。
- Controller 是管理信任根，Endpoint 所有者保留本地授权上限；自有长期设备可首次显式委托。默认 Auto 静默只在有效授权范围内生效，不扩大权限。无入站不等于安全；普通用户 Shell 仍可能读取敏感数据，禁止 sudo 开关不等于 OS 强制限制。
- 一次性邀请绑定 Controller 身份、预期 Relay、随机 invite_id、目标 NodeID/模式、期限、授权范围摘要及协议版本。邀请秘密不放 URL、Relay 日志或 UI 诊断；有效期短且与协助期限独立，Controller 原子消费，防并发、过期与重放。接入/重连凭据与邀请分开；重连不能延长所有者授权。
- 通过独立可信渠道验证 Controller 与 Endpoint 公钥/指纹或受验证证书，双方认证后才接受任务。长期设备凭据安全存放；临时会话密钥内存。不能仅凭共享 Relay 密钥认证终端或自动提升授权。错误节点、旧 epoch、篡改、重放、降级均拒绝。
- 每次操作核对身份、NodeID、lease epoch、期限、授权与能力；终止先失效再清理，断网时本地续租过期 fail closed。节点接入、资源分配、OS 许可各自独立。

## 6. 模块间协议候选

网络承载优先验证 HTTPS/TLS 1.3 + 双向可靠通道；HTTP/1.1 Upgrade 只是候选，企业代理不支持时明确失败，是否采用成熟 WebSocket/HTTP2 等承载由 P4 测试决定。外层 TLS 保护到 Relay；内层使用成熟、双向认证的端到端安全通道（优先评估 Go TLS 1.3 over relay stream，独立证书/可信公钥绑定；经专项评审才选择其他标准握手）。不把裸 X25519 + AES-GCM 当作已完成协议。必须证明身份绑定、完整性、方向密钥/nonce 安全、重放防护、版本协商及失败关闭；不得把业务明文降级为仅外层 TLS。

中继层仅需要建立/关闭连接、绑定受验证路由、打开/关闭逻辑流、转发字节、流控与保活。原 RFC 的 12 字节帧头（version/type/flags/reserved/stream_id/length）可作为内部候选，但非冻结 wire ABI；在比较成熟多路复用实现后确定。帧长、流数量、每连接/每节点队列、速率与超时必须有界；拒绝未知版本、超长帧、无效流；慢消费者不阻塞其他节点。控制帧可见范围最小化，授权信息与执行请求进入端到端加密通道。任务层协议仅传递 Execution Contract 的接受证据、请求、IO/cursor、状态等语义，不在 Relay 重新实现。

| 边界 | 责任 |
| --- | --- |
| Controller ↔ Relay | 独立准入凭据、连接路由/资源限额；Relay 不拥有业务令牌 |
| Endpoint ↔ Relay | 受限路由注册与转发，不能越权连接其他会话 |
| Controller ↔ Endpoint | 端到端认证、授权租约、能力协商、执行契约、去重、状态与输出 |
| Endpoint ↔ OS | 本地账户/沙箱、原生执行内核、监督器、清理及证据 |

建议源码模块 internal/relay（承载与中继）、internal/execution（契约）、internal/endpoint（复用执行内核，实际包布局按 Phase 1 确定）；不在 relay 包引入 gateway/store，也不在 engine 添加无约束 workerRelay 分支。首版复用现有二进制返回能力和明确大小限制，不引入独立大文件传输协议。资源发现与远端 MCP 只通过同一授权执行接口接入。

## 7. 决策记录与剩余评审

| 决策 | 共识/建议 |
| --- | --- |
| 模块名称 | Magterm Relay；整体 Unified Execution Fabric |
| Windows | 首版不纳入；Unix-like 分平台真实验收 |
| 部署 | 单一自建 Relay，不新增中心 SaaS；独立准入与端点身份，拒绝万能执行密钥 |
| 临时提权 | 首版禁止；必须验证 OS 限制，不仅禁 UI 开关 |
| 文件传输 | 复用已有小体积二进制能力，大文件另行评估 |
| 分发入口 | 一行指令是体验目标；可信 Release 制品签名/摘要、身份绑定与显式确认是硬门禁，不默认 curl \| sh 信任中继 |
| 协议选择 | TLS 内层/成熟多路复用和外层承载待实证安全评审 |
| 临时安全域 | 执行账户、OS 约束、租约续期、进程清理与未知状态验收后定稿 |

以上不代表安全协议已实现或已审计。先完成基线、契约和节点注册，再进入 Relay；禁止把 demo 跑通作为开放公网生产使用的充分条件。K1–K10 验收见契约，具体 Phase 见路线图。

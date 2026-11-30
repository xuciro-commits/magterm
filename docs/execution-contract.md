# Execution Contract v1 · 统一执行契约

状态：联合评审候选，尚未实现。本文是内部执行语义、接口、状态与迁移的唯一规格；产品原则见 [design.md](design.md)，中继通信见 [relay-architecture.md](relay-architecture.md)，交付顺序见 [roadmap.md](roadmap.md)。这里的 v1 不是现有公开 MCP Protocol 1.0 的新版本。

## 1. 目标和非目标

在不重写现有 Local/SSH Shell、PTY、流控、ControlMaster、Reliable SSH 监督器的前提下，将新增执行后端的改动限制在适配器、接入及必要的授权生命周期。Controller 内嵌本机 Endpoint；免安装 SSH 是另一种契约适配，不要求远端运行 Endpoint。Relay 只传输，绝不成为第二套执行引擎。公开五原语 Schema 保持锁定。首期不引入通用调度器、策略 DSL、插件框架、服务网格、虚拟文件系统或虚拟网卡。

## 2. 五个概念与责任

| 概念 | 唯一职责 | 不负责 |
| --- | --- | --- |
| Node | 执行资源稳定身份、所有者、生命周期、能力声明 | 网络地址、任务调度 |
| Transport | 双向字节通道、连接、流控、重连 | 命令解释、授权、任务结果 |
| Executor | OS 进程、PTY、输入输出、信号、退出证据 | AI 宿主与公网路由 |
| Capability | 可观察的 OS/执行/资源能力 | 自动授予权限 |
| Policy | Controller 与设备所有者的有效授权交集 | 网络承载与执行器实现 |

Controller 持有公开 MCP、任务索引、身份、资源版本、授权、审计及 UI。Endpoint 持有实际执行证据和本地强约束；Relay 持有易失连接路由。NodeID 不从 IP、hostname、机器名或连接方式推导。同一设备换连接必须经可信的所有者绑定；不同 OS 账户或执行域默认是不同节点，不依据硬件信息自动合并。

## 3. 现有事实与收敛方式

当前 engine.Node 以 name 为 SQLite 主键并保存 mode、SSH/URL 配置；Store.StartWithIdempotency 按 local / native SSH 分支解析权限，其他网关模式由 gateway 转发。worker、Unix control socket、SSH 监督器已承担实际执行；SendSignal / ResizeSession / WriteInput / ReadJobStream 依赖既有控制与输出。jobs 和 idempotency_keys 持久化，现有 Shell 幂等键按 actor+request_id 查重（不能据此宣称已有跨传输指纹冲突保护）。现有 MCP RPC 任务具有独立指纹与结果生命周期。Node 探测、遥测、sudo 也存在接入分支。以上不是已经实现统一契约的证据。

Phase 1 先用薄适配器统一选择、启动、IO 和观测路径，复用真实原语；接口按下面语义收敛，不为凑接口数改变行为。现有 gateway proxy/direct/tailscale/ssh_tunnel 不删除：先保留代理兼容适配，后续在有真实验收时归一。未验收路径不得自动切换到 Relay。

## 4. Go 接口候选

以下为可审阅的签名和数据模型草案（不是现有 Go API）。候选包 internal/execution，不能反向 import gateway 或 Store；若 Phase 1 放在 engine 内更简单，先保持包内接口，待依赖方向稳定再提取。不强制为每个概念建立包。Controller 先解析授权、目标及 Spec，Executor 不接受原始模型提供的权限声明。

```go
package execution

import (
    "context"
    "time"
)

type NodeID string
type JobID string
type RequestID string
type Generation uint64
type Capability uint64

const (
    SupportsPTY Capability = 1 << iota
    SupportsResume
    SupportsSudo
    SupportsStdin
    SupportsSignal
    SupportsResize
    SupportsTelemetry
    SupportsNativeMCP
)

type Target struct {
    Node NodeID
    RouteGeneration Generation // pin accepted execution to a verified route
}
type Authz struct {
    Actor string
    GrantID string
    PolicyEpoch uint64
    NotAfter time.Time // zero only where policy explicitly allows
}
// Internal authorization context, produced by trusted controller;
// on the wire it is authenticated and intersected with endpoint policy.
type Launch struct {
    Target Target
    Job JobID
    Request RequestID
    Fingerprint [32]byte
    Authorization Authz
    Cwd string
    Command string
    Argv []string
    Env map[string]string
    Stdin []byte
    StdinEOF bool
    PTY bool
    Cols, Rows uint16
    Deadline time.Time
    // Privilege is an approved intent, not an OS credential or caller flag.
    Privilege bool
}
type Ref struct {
    Target Target
    Job JobID
}
type Receipt struct {
    Ref Ref
    Reused bool
    // An accepted receipt is durable where resume is advertised.
    AcceptedAt time.Time
}
type IORequest struct {
    Ref Ref
    Authorization Authz
    // Cursor is an opaque stable stream offset, zero starts reading.
    Cursor uint64
    MaxBytes uint32
    Wait time.Duration
    Input []byte
    EOF bool
    InputSequence uint64 // nonzero when Input/EOF is present
}
type Chunk struct {
    Stream string // stdout, stderr, or pty
    Data []byte
}
type IOResult struct {
    Chunks []Chunk
    NextCursor uint64
    Gap bool
    State JobState
}
type JobState struct {
    State string
    ExitCode *int
    Signal string
    ObservedAt time.Time
}
type SignalRequest struct {
    Ref Ref
    Authorization Authz
    Signal string
    OperationID RequestID
}
type ResizeRequest struct {
    Ref Ref
    Authorization Authz
    Cols, Rows uint16
    OperationID RequestID
}
type InspectRequest struct {
    Target Target
    Authorization Authz
    Job *JobID // nil means node inspection
    Telemetry bool // opt-in; no implicit sampling on every read
}
type NodeInfo struct {
    OS, Arch string
    Capabilities Capability
    KnownCapabilities Capability
    ObservedAt time.Time
}
type Telemetry struct {
    SampledAt time.Time
    CPUPercent, MemoryPercent, DiskPercent, GPUPercent *float64
}
type Inspection struct {
    Node *NodeInfo
    Telemetry *Telemetry
    Job *JobState
}
type CloseRequest struct {
    Ref Ref
    Authorization Authz
    OperationID RequestID
}

type Backend interface {
    Start(context.Context, Launch) (Receipt, error)
    OpenSession(context.Context, Launch) (Receipt, error)
    IO(context.Context, IORequest) (IOResult, error)
    Signal(context.Context, SignalRequest) error
    Resize(context.Context, ResizeRequest) error
    Inspect(context.Context, InspectRequest) (Inspection, error)
    Close(context.Context, CloseRequest) (JobState, error)
}
```

OpenSession 复用 Start 的启动机制但明确持久语义；Close 只关闭指定执行对象（不是撤销整个节点），必须返回观测状态，不伪造进程已终止。连接释放属于 Transport。会话命令、PTY 输入通过已有 session/IO 管道映射；输入和 EOF 各有顺序与去重证据。Inspect 统一 Probe、按需 Telemetry 及单任务观测；不把 sudo 密码放入 Inspect/Launch/审计。VerifySudo 属于现有独立管理员授权流程，通过后端的受控特权适配验证 OS 能力，只有策略允许才可进入该流程，不是第八个公开原语。可选特权辅助能力不要求所有后端实现。

能力位图区分 known 与 supported（未知不等于支持或不支持）；声明是执行端能力而非授权。传输协商交集、操作系统限制、策略共同决定有效能力。Native SSH 无法证明某项能力时返回未知或不支持，不用脚本猜测后静默放行。Capability 不能解释为所有 MCP 服务都已安装。

## 5. 五原语与错误边界

| 公开原语 | 内部映射 |
| --- | --- |
| exec | Start；已授权 MCP 调用仍走同一现有 RPC Runtime；传输不改变类型化结果 |
| session | OpenSession、IO、Resize、Close；list 查询 Controller 任务索引 |
| io | IO、Signal；读取按已有公开游标语义适配 |
| jobs | 持久任务索引 + 按需 Inspect；不直接扫描所有节点 |
| nodes | Node Registry + Inspect；动态资源仍由现有发现机制负责 |

保持公开参数、默认静默、15s 让出、超时、真实退出码及内容格式；内部字段不直接暴露给 MCP。公开 request_id 可选，Controller 在内部为每次接受生成稳定 ID。原有调用重试语义保留；跨传输扩展的指纹冲突保护需兼容测试、记录明确错误，不偷偷改 Schema。错误类型最小集合：denied、unsupported、conflict、unavailable、outcome_unknown、expired、gap、invalid。映射现有错误包装，不增加第六原语。

## 6. 任务与重连语义（K5/K7）

Controller 在发出 Start/OpenSession 前原子保存 job_id、actor、request_id、NodeID、规范化请求指纹、目标路由代次及授权版本；不让网络重试生成新 JobID。Endpoint 在接受前检查本地租约和身份，按受认证的 controller + NodeID + request_id 记录接受证据；重复同指纹返回原 receipt，异指纹拒绝。请求指纹覆盖有效执行语义（目标、cwd、command/argv、env、PTY、输入、期限等），不把秘密打印到日志。现有公开 actor+request_id 唯一性不得因节点分离而变弱。

接收证据与 OS 启动之间不能假定分布式原子事务。若进程已启动但确认丢失，返回 outcome_unknown，查询同一执行对象的权威证据后再决定；无法确认时禁止自动重放。支持跨重启 Resume 必须有持久接受/输出证据与监督器恢复；临时内存 Endpoint 重启后不承诺恢复，旧租约失效，不重放。输入、Signal、Resize、Close 的重复请求使用操作 ID/输入序号；未知的非幂等输入不自动补发。

任务状态与连接状态正交：starting/running/终态依据执行证据；offline/reconnecting 属于节点连接；未知执行结果标为 unknown 或现有 lost/interrupted 的兼容表示，绝非 succeeded/cancelled。取消是请求，确认退出才报告终态。输出按稳定 cursor 保持字节序及流归属，缓冲被回收时明确 gap/truncated，不伪称无损。PTY 本身合流不捏造独立 stderr。原有任务停留在已接受路由/执行实例；连接切换只影响新任务，除非后端证明同一执行域与可续接证据。

## 7. 双边权限与临时注册表

有效权限 = Controller Grant ∩ Endpoint Owner Policy ∩ OS 权限 ∩ 能力。自有长期设备首次显式信任并绑定 Controller，后续默认由控制台统一设置，不重复弹窗；Endpoint 仍执行初始授权的上限及撤销。临时协助前台运行，限时、无自动提权、显式退出、默认不开放任何智能体；接入者确认明确的账户和权限范围后才开始。控制端可在邀请时选择授权对象，Endpoint 确认相同范围；节点接入与授权是两个不同事件。旧 wildcard 不隐式覆盖临时节点；用户确认的临时授权仅绑定唯一 NodeID 和 lease epoch。禁止使用普通 Shell 包装器冒充 OS 沙箱；若系统无法约束直接 sudo/su 或特权账户，拒绝声称“禁止提权”，首版严格临时模式须拒绝不满足的环境，或明确采用经验证的低权限执行域。资源、文件和桌面能力各自授权。

ephemeralNodes 是内存注册表（唯一随机 ID、租约、连接代次、授权上限、最后观测）；Node()/Nodes() 及所有授权、路由、资源查询通过统一 Registry，不绕过。暂时断网在有效租约内等待重连，终止/过期先原子失效权限再清理。Controller 重启丢弃临时注册，旧邀请不得复活；Endpoint 通过本地截止时间及短期续租失效停止接受任务，尽力终止其管理的进程组。已发生的 job/audit 仍在持久存储中；不得因节点消失隐藏历史，也不得承诺清除脱离进程组的任务或业务副作用。清理前记录未确认退出和必要的历史显示元数据。

## 8. SQLite 平滑迁移（提案，不是已执行 SQL）

当前 nodes.name 是主键，client_grants.allowed_nodes 为 JSON 名称列表，jobs.node/spec、node_sudo、capability_bindings/grants、mcp_servers/mcp_jobs、资源来源及 token/SSH/Keychain 路径存在名称引用；删除节点有清理触发器。先完整盘点真实引用及旧触发器，不直接改主键或删除重建数据库。

| 阶段 | 存储策略 | 回退 |
| --- | --- | --- |
| P0/P1 | 冻结已验证基线、备份并在副本上回归；薄接口保持原表和原名称 | 代码回退，无 schema 变化 |
| P2a | 事务性新增 identity 映射表（稳定 node_id、唯一 legacy_name、created、retired），含 local；已有记录逐个分配并重复运行验证 | 原表原值保留；老程序仍可读取；禁止旧程序创建映射缺失的节点后盲切 |
| P2b | 新增 connection 记录（connection_id、node_id、kind、现有配置引用、generation），初始每节点一个当前路由；旧 nodes 行仍是兼容投影，写入由唯一 Registry 管理，禁止同时独立写两份权威 | 功能开关回原路由；校验投影与映射相符 |
| P2c | 授权/任务/资源先经映射解析；逐步增加 node_id 或等价关联，保留历史名称和原 JSON/URI；同一事务更新关联，先读校验再切权威 | 双读核对且兼容写入期间可回切；超出旧能力的数据禁止降级 |
| P3+ | 临时节点不进入 nodes；持久任务/审计增加 NodeID、当时 label、lease epoch 与路由证据，独立于注册存活；持久 Endpoint 使用相同身份映射 | 清退临时租约，保留历史；不重建已失效连接 |

P2a 示例逻辑表：node_identity(node_id PK, legacy_name UNIQUE, created, retired_at)，node_connection(connection_id PK, node_id FK, kind, config_ref, generation, enabled)。这是最低限度概念模型，不直接作为最终 DDL；只有需要多路连接时才引入第二张表。临时 ID 与长期 ID 命名空间隔离。删除长期节点须保留身份 tombstone，禁止重用旧 ID/别名使旧授权复活；如必须复用显示名，由新身份映射确保权限不继承。映射未验证完成前冻结重命名、多路绑定和新 Relay 接入。旧 '*' 保持已有长期行为，新增临时例外严格拒绝。

每步检查 SQLite integrity_check / foreign_key_check、行数、授权等价、历史 job/资源引用、重复迁移、崩溃事务回滚及备份恢复。不得为支持旧版本把新数据静默删除；在线升级的可逆 schema 与二进制回退必须共同验收。升级含无法由旧版本理解的身份/租约时禁止直接降级，需先关闭相关能力并按明确迁移路径处理。实际 DDL 在 Phase 2 基于当前 schema 和测试决定。

## 9. K1–K10 长期架构测试矩阵

| ID | 不变量 | 最低持久测试与通过标准 |
| --- | --- | --- |
| K1 | 接入无关性 | Local/Native SSH/Reliable SSH/Endpoint 共享契约套件；argv、cwd/env、stdout/stderr、退出码、PTY/信号、超时与可选能力结果一致；缺能力明确返回 unsupported |
| K2 | 身份稳定性 | 可信路由绑定与切换保持 NodeID、旧 job/授权/资源引用；冒名、同名、不同 OS 域及未经验证绑定不合并 |
| K3 | 权限不可扩张 | Controller 许可/Endpoint 拒绝及反向组合、过期/撤销竞态、旧 wildcard、普通 Shell 直接提权尝试；禁止新接受，真实 OS 约束验证 |
| K4 | 传输保密与完整性 | 在攻击性中继夹具观测只见密文/元数据；冒充、篡改、截断、重放、错节点/会话、密钥协商失败均拒绝；不记录邀请秘密 |
| K5 | 任务不重复 | Start 同 ID 同/异指纹、并发、接受/启动/ACK 各阶段丢包、重启；无自动重复 OS 副作用，未知结果明确 |
| K6 | 撤销有效性 | 邀请并发消费、过期、撤销与重连/排队竞态、Controller 重启、Endpoint 续租断开；旧 epoch 不得接受新请求 |
| K7 | 状态真实性 | 断网、Relay 重启、任务仍运行、取消无 ACK、Endpoint 崩溃；仅凭真实退出证据结束，未知不得显示成功/已停止 |
| K8 | 能力诚实性 | 无 PTY/sudo/Resume/遥测设备、未知能力位、版本协商、BusyBox；UI 和 API 同时报告限制，不虚构指标 |
| K9 | 字节完整性 | 跨三后端二进制随机数据、stdin/EOF、分片/游标、慢消费者、PTY 合流；完整输出 hash 等价；丢失标 gap |
| K10 | 故障隔离性 | 两节点并发、慢节点/洪泛/断连、队列与内存上限、连接回收；无串扰或跨节点授权泄露 |

每阶段维护共用测试夹具，不按后端复制一套业务测试。Local 与真实 SSH 先作为对照；Relay 在 P4 后加入，安全与断连场景需 race、故障注入和实际跨网验收。网关协议测试、桥接测试与实际宿主验收分别记录；五台真机是目标清单，需要逐台确认在线、系统与实际能力，不假设已全部通过。测试结果绑定候选 SHA 与环境。

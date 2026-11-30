# Execution Contract v1 · 统一执行契约

状态：联合评审候选，尚未实现。本文是内部执行语义、接口、状态与迁移的唯一规格；产品原则见 [design.md](design.md)，中继通信见 [relay-architecture.md](relay-architecture.md)，交付顺序见 [roadmap.md](roadmap.md)。这里的 v1 是内部接口版本，不改变公开 MCP Protocol 1.0。

## 1. 目标与非目标

在不重写现有 Local/SSH Shell、PTY、流控、ControlMaster、Reliable SSH（含 OpenWrt/BusyBox 兼容）的前提下，将新增执行后端的改动收敛在适配器与接入层。Controller 内嵌本机 Endpoint；SSH 保持免安装；Relay 只做密文传输，绝不演变为第二套执行引擎。

首期不做通用分布式调度器、策略 DSL、插件框架、虚拟文件系统或虚拟网卡（TUN/TAP）。

## 2. 五概念正交分离

| 概念 | 唯一职责 | 不负责 |
| --- | --- | --- |
| Node | 执行资源稳定身份、所有者、生命周期、能力声明 | 网络地址、任务调度 |
| Transport | 双向字节通道、连接、流控、重连 | 命令解释、授权、任务结果 |
| Executor | OS 进程、PTY、输入输出、信号、退出证据 | AI 宿主与公网路由 |
| Capability | 可观察的 OS/执行/设备原子能力 | 自动授予权限 |
| Policy | Controller 与设备所有者的有效授权交集 | 网络承载与执行器实现 |

NodeID 不从 IP、hostname 或连接方式推导；同一设备更换连接方式（局域网 SSH / Tailscale / Relay）经所有者验证绑定后保持同一 NodeID。不同 OS 账户或执行域默认视为不同节点。

## 3. 精简 Go 接口候选

候选包 `internal/execution`（Phase 1 可先置于 `internal/engine` 内保持简单，待依赖稳定再独立）；保持极简刚性，只暴露 7 个正交操作，去掉过早设计的重型内部字段：

```go
package execution

import (
    "context"
    "time"
)

type NodeID string
type JobID string
type RequestID string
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
    SupportsDeviceAPI // 移动/工业终端原生原子能力（摄像头/定位/扫码/通知/传感器等）
)

type Launch struct {
    Node        NodeID
    Job         JobID
    Request     RequestID // 幂等键（K5）
    Fingerprint [32]byte  // 规范化请求摘要，防同 ID 异参冲突
    Actor       string
    Cwd         string
    Command     string
    Argv        []string
    Env         map[string]string
    Stdin       []byte
    StdinEOF    bool
    PTY         bool
    Cols, Rows  uint16
    Deadline    time.Time
    Privilege   bool // 经策略批准的提权意图，不含明文凭据
}

type Ref struct {
    Node NodeID
    Job  JobID
}

type Receipt struct {
    Ref        Ref
    Reused     bool
    AcceptedAt time.Time
}

type IORequest struct {
    Ref      Ref
    Cursor   uint64
    MaxBytes uint32
    Wait     time.Duration
    Input    []byte
    EOF      bool
}

type Chunk struct {
    Stream string // stdout, stderr, or pty
    Data   []byte
}

type JobState struct {
    State      string
    ExitCode   *int
    Signal     string
    ObservedAt time.Time
}

type IOResult struct {
    Chunks     []Chunk
    NextCursor uint64
    Gap        bool
    State      JobState
}

type SignalRequest struct {
    Ref    Ref
    Signal string
}

type ResizeRequest struct {
    Ref        Ref
    Cols, Rows uint16
}

type InspectRequest struct {
    Node      NodeID
    Job       *JobID // nil 表示节点探测
    Telemetry bool   // 显式按需采样，不隐式轮询
}

type NodeInfo struct {
    OS, Arch     string
    Capabilities Capability
    ObservedAt   time.Time
}

type Telemetry struct {
    SampledAt                                     time.Time
    CPUPercent, MemoryPercent, DiskPercent, GPUPercent *float64
}

type Inspection struct {
    Node      *NodeInfo
    Telemetry *Telemetry
    Job       *JobState
}

type Backend interface {
    Start(context.Context, Launch) (Receipt, error)
    OpenSession(context.Context, Launch) (Receipt, error)
    IO(context.Context, IORequest) (IOResult, error)
    Signal(context.Context, SignalRequest) error
    Resize(context.Context, ResizeRequest) error
    Inspect(context.Context, InspectRequest) (Inspection, error)
    Close(context.Context, Ref) (JobState, error)
}
```

- `Close` 只关闭指定执行对象并返回观测状态，不撤销节点；连接释放归 Transport。
- `Inspect` 统一节点探测、按需遥测与单任务查询；`sudo` 凭据属于独立管理员授权流程，绝不进入 `Launch`、`Inspect` 或审计日志。
- `Capability` 诚实声明后端实际支持的能力，不支持的能力必须明确返回 `unsupported`，禁止靠脚本猜或静默降级。

## 4. Android 与工业边缘端适配模型

Android（手机、平板、工业 PDA、车载工控终端）底层为 `linux/arm64`，通过同一套 `Execution Contract` 纳入阵营，**不扩充公开五原语**，按成熟度支持三条渐进路径：

| 形态 | 机制 | 适用场景 | 能力特征 |
| --- | --- | --- | --- |
| **验证期：Termux + SSH** | Termux 开启 OpenSSH（`8022`）+ `termux-api`，直接复用现有 SSH 后端 | 个人手机、零开发快速验证 | `SupportsSudo=0`，使用 `$HOME`/`$TMPDIR` 与 `$PREFIX`，通过 `termux-*` 调用相机/定位/剪贴板/通知 |
| **固定产线期：ADB 桥接** | 旁路边缘网关通过 USB/无线 `adb` 将固定工业平板/PDA 暴露为标准节点 | 机柜/产线免装 App 的固定安卓设备 | 免装 APK，可抓屏、跑 `adb shell`、读日志 |
| **产品化期：极薄 Endpoint APK** | 几 MB 原生安卓壳内嵌 `CGO_ENABLED=0` `linux/arm64` Endpoint 二进制 + Foreground Service 保活 | 客户手机、工业 PDA、AGV/巡检终端 | 无需 Termux、扫码即接入；原生 Android API 暴露摄像头/定位/扫码/电量/串口；`SupportsDeviceAPI=1` |

- **私有工业硬件 SDK 适配原则**：对于厂商封闭的专用硬件（如特定扫码头、UHF RFID、CAN/RS485），在终端侧提供极薄 CLI 桥接命令输出标准 JSON 到 stdout，再由 Magterm 固化为 Skill 或轻量工具，避免为每个工业场景开发独立业务 App。
- **非 Root 沙箱边界**：未 Root 的 Android 终端天然不具备 `sudo` 权限（`SupportsSudo=0`），在双边权限与安全性上天然契合 K3/K8。

## 5. 五原语映射、幂等与状态真实性（K5 / K7）

- **五原语映射**：`exec` → `Start`（共享 MCP 仍走现有 RPC Runtime）；`session` → `OpenSession / IO / Resize / Close`；`io` → `IO / Signal`；`jobs` → Controller 任务索引 + 按需 `Inspect`；`nodes` → 统一 Registry + `Inspect`。
- **任务不重复（K5）**：Controller 发出 `Start/OpenSession` 前原子持久化 `JobID + RequestID + Fingerprint`；Endpoint 按 `RequestID` 去重，同指纹返回原 `Receipt`，异指纹拒绝。确认丢失时返回 `outcome_unknown`，查权威证据后决策，禁止盲目重放。
- **状态真实性（K7）**：连接状态（`online / offline / reconnecting`）与任务状态（`starting / running / 终态 / unknown`）严格正交；断网不代表任务已停止，未知状态绝不伪报成功。

## 6. 双边授权与 SQLite 渐进迁移

- **双边授权（K3）**：自有长期设备首次信任后由控制台单点管理；临时协助节点以内存注册表（`ephemeralNodes`）独立维护，默认限时 2 小时、禁提权、不继承旧 `*` 通配授权，Controller 重启自动清零，但历史任务与审计永久保留。
- **SQLite 渐进迁移（不推倒重建）**：
  1. **P1**：不改现有 `nodes` 表，仅在代码层收敛 `Backend` 接口与 Local/SSH 适配；
  2. **P2**：事务性增加稳定 `NodeID` 与现有 `name` 的映射表及内存临时节点表，旧 `nodes` 行保持兼容投影；
  3. **P3+**：按需把授权、任务与资源引用渐进关联至 `NodeID`，每步验证 `integrity_check`、重复迁移与回退安全。

## 7. K1–K10 长期架构不变量

| ID | 不变量 | 验收标准 |
| --- | --- | --- |
| K1 | 接入无关性 | Local / SSH / Endpoint 共享契约套件，语义一致；缺能力返回 `unsupported` |
| K2 | 身份稳定性 | 可信换路保持 `NodeID` 与历史引用；冒名或不同 OS 域不合并 |
| K3 | 权限不可扩张 | Controller 与 Endpoint 所有者授权取交集；临时节点不继承旧 wildcard |
| K4 | 传输保密性 | 恶意 Relay 夹具仅见密文与路由元数据；篡改/重放/错节点均拒绝 |
| K5 | 任务不重复 | 并发、丢包、重连不重复产生 OS 副作用，异指纹拒绝 |
| K6 | 撤销有效性 | 令牌消费/过期/撤销后拒绝新任务，旧租约失效 |
| K7 | 状态真实性 | 断网/Relay 重启不伪造任务已停或成功 |
| K8 | 能力诚实性 | OpenWrt/BusyBox、Android 非 Root、无 GPU 设备诚实报告能力与未知项 |
| K9 | 字节完整性 | 跨后端二进制输出 hash 一致，缓冲丢失明确标记 `gap` |
| K10 | 故障隔离性 | 单节点慢消费/洪泛/失联不影响其他节点 |

# AX Observation：摩擦观测、脱敏取证、只读连续性自检与双环演进规范

状态：经独立架构审查（`cm_e22ee7d5eeb1`）修订并冻结 Engine API 契约；Engine 与 Gateway 分线实施。
基线：`39e9f56`（`v1.2.11` 主线）。
分工与所有权：
- **Gemini（Engine 线）**：`docs/ax-observation.md`、`internal/engine/{ax_observation.go,collab_self.go,route_trace.go}` 及引擎并发/安全单测（严禁修改 `internal/gateway/*` 与 `main`）。
- **ChatGPT（Gateway 线 & 唯一合并负责人）**：`internal/gateway/*` 双入口路由接入、`RouteTrace` 认证后作用域绑定、管理端 HTTP/CLI 导出、帮助目录及集成回归，最后统一合入 `main`。

---

## 1. 目标、边界与不变量

`AX Observation` 为 Magterm 建立低开销的体验观测与连续性恢复底座，遵循“收集不等于立项、减法优先演进、绝不造第二套复杂系统”原则。

### 1.1 四大能力模块（AX01–AX04）
- **AX01 极简摩擦采集与单表账本**：支持 `exec/session/io` 顺风可选 `friction` 与旧宿主保底 `exec(capability="feedback", operation="submit")`；有界同步事务落盘、`request_id` 幂等去重、原子 SQLite 滚动配额与 `2,000` 条硬上限保护。
- **AX02 认证后工牌级证据隔离与四层分账**：在身份认证解析后向 `RouteTrace` 绑定私有会话作用域，仅提取经白名单归一化的纯元数据轨迹；严格分离 AI 主观陈述、网关局部观测、局部路由线索与主人归并结论。
- **AX03 纯只读 `Self-Context` 连续性自检**：仅保留 `nodes(action="inspect", id="self")` 与 `exec(capability="collab", operation="self")` 双入口；必须在通用 `prepareDispatchCollab` 之前走**纯只读身份解析**（零工牌分配、零状态推进、零消息消费、零进展刷新），`mux_` 共享桥接无原生锚或有效 `handle` 时如实返回 `unresolved`，绝不凭 `BoundConnID` 或 `job_id` 串借他人身份。
- **AX04 管理端聚合查询、人工归并与双环评估**：仅 `Admin` 可查询/归并/导出 Markdown（普通客户端 `403`）；基于真实样本人工评估（`actor` 仅代表客户端凭据而非模型家族），不引入自动摩擦检测器、LLM 分类器或审批流。

### 1.2 明确非目标
- 不增加第六个 MCP 原语，不建新数据库或后台轮询协程，不自动修改代码或权限，不在提交仓库前跳过人工脱敏复核。

---

## 2. 身份、只读边界与信任模型（P0 核心契约）

### 2.1 纯只读会话解析 `ResolveCollabIdentityReadOnly`
现有 `TouchWorker` 会分配新工牌、递增 `CallSeq`、改写 `BoundConnID` 并持久化；`prepareDispatchCollab` 还会触发 `AutoAck`、捎带领信与 `SetCollabListenIntent`；`ComputeWorkerHUD` 会调用 `maintainCollabMessages` 执行过期写操作。
因此 **`self` 查询与只读身份判定严禁调用 `TouchWorker` / `ComputeWorkerHUD`**，必须使用独立纯只读解析器 `ResolveCollabIdentityReadOnly(p Principal, in CollabReadOnlyIdentityInput)`：

1. **禁止从参数继承或窥探他人**：
   - 严禁接受 `task_id` / `job_id` 继承工牌；
   - 若调用方传入非空 `ExplicitWorker` 且与下述可信解析结果不一致，立即返回 `ErrDenied`（`EffectNone`）。
2. **三级只读身份判定（严格区分共享桥接 `mux_`）**：
   - **原生可信锚（`native`）**：已认证宿主请求携带可识别 `_meta` 会话标识且命中未移除工位 → `State="resolved"`, `Confirmed=true`, `ExposeHandle=false`。
   - **显式能力票据（`handle`）**：请求携带合法 `ch_...` 且命中同 `actor` 未移除工位 → `State="resolved"`, `Confirmed=true`, `ExposeHandle=true`。
   - **独占单连接（`connection`）**：**仅当 `SessionKey != ""` 且不以 `"mux_"` 开头**（`mux_` 为本地多会话共享 stdio 桥，绝非单一会话证明！），且 `byConn[actor+"\x00"+SessionKey]` 指向未确认、无原生锚、当前连接在线的同 `actor` 工位 → `State="resolved"`, `Confirmed=false`, `ExposeHandle=true`。
   - **未解析（`unresolved`）**：包括 `mux_` 共享连接未传原生锚/有效 `handle`、未知连接或首次未建牌连接 → 返回 `State="unresolved"`，不分配工牌、不返回任何他人工位的 `handle` / `claims` / 任务 / 轨迹。
3. **反馈写入时的身份降级**：
   - 独立 `feedback/submit` 若处于 `unresolved`（例如共享桥新会话首条直接提反馈），允许以 `actor=p.Name, worker_id="", identity_kind="unresolved"` 记录主观反馈，但 **`sanitized_traces` 强制为空数组 `[]`**，绝不跨会话拼接连接历史。

### 2.2 `RouteTrace` 私有作用域绑定与白名单脱敏（P0-2）
1. **私有字段不污染公开拓扑 JSON**：
   在 `RouteCall` 增加包内私有字段（不导出到 `/api/v1/topology` JSON）：`workerID string`、`connScope string`、`identityConfirmed bool`、`capability string`、`operation string`、`errClass string`。
   同时允许网关为 `nodes`、`exec(capability=...)`、`session`、`io`、`jobs` 在完成身份解析后调用 `s.Routes.BindAXScope(...)` 与 `s.Routes.SetAXErrClass(...)`。
2. **严格白名单归一化（防未验证文本注入证据）**：
   - `Tool` 仅限：`exec` | `session` | `io` | `jobs` | `nodes`。
   - `Capability` 仅限已注册内置能力名（`collab` | `catalog` | `feedback` | `human` | `glass` | `cua-driver` | `agent-browser`）或已存在 `mcp-<id>` 前缀校验值；其余未验证输入一律记为 `"unknown"`。
   - `Operation` / `Action` 仅限已知操作枚举（如 `board` | `checkin` | `self` | `done` | `send` | `reply` | `withdraw` | `ack` | `inbox` | `wait` | `wake` | `search` | `inspect` | `submit` | `open` | `exec` | `close` | `list` | `resize` | `protocol` | `discover` | `describe`）或长度 `<=32` 的纯 ASCII 标识符 `[a-zA-Z0-9_/-]`，否则记为 `"other"`。
   - `Node` 仅限 `"local"` 或当前 `Store` 中真实存在的节点名，非法节点一律记为 `"(invalid)"`。
   - `ErrClass` 仅限固定枚举：`ok` | `denied` | `not_found` | `invalid_arg` | `conflict` | `workspace_bounds` | `rate_limited` | `capacity` | `timeout` | `exec_nonzero` | `internal`（**严禁把 `err.Error()` 原始错误文本或 `RouteDetail` 写入轨迹！**）。
3. **轨迹截取窗口与共享连接隔离**：
   - `Confirmed == true`（`native` 或已验证 `handle`）：仅取 `r.Actor == actor && r.workerID == workerID` 且 `now - r.Started <= 10min` 的最近 `<=5` 条。
   - `Confirmed == false` 且非 `mux_` 独占连接：仅取 `r.Actor == actor && r.workerID == workerID && r.connScope == connScope` 且 `now - r.Started <= 60s` 的最近 `<=3` 条。
   - `unresolved` 或 `mux_` 未确认连接：**强制返回 0 条轨迹**。
4. **主观文本敏感模式防护与诚实边界**：
   - 提交的 `body/intent/workaround/expectation/hypothesis` 经过确定性敏感模式清洗：自动掩码已知凭证格式（`mt_adm_*`、`mt_cli_*`、`mt_mob_*`、`ch_*` 会话票据、宿主会话 URL 定位符、`sk-*`、`ghp_*`、`github_pat_*`、`AKIA*`、`Bearer ...`），若检测到 PEM 私钥块（`-----BEGIN `）直接以 `EffectNone` 拒绝写入并提示移除密钥。
   - **诚实免责声明**：正则清洗无法保证自由文本 100% 不含业务敏感信息；导出 Markdown 仅落地本地管理输出，归档进 Git 仓库前必须由人工复核。

---

## 3. AX01：有界同步写入、幂等、Effect 与配额契约

### 3.1 写入时序、失败语义与幂等（P1-1）
1. **有界同步持久化（无后台无界协程）**：
   - 写入在当前请求上下文内以有界 SQLite 事务（受 `busy_timeout` 约束）同步完成，**仅当 `tx.Commit()` 成功后**才返回 `recorded` 回执与真实编号 `AX-Fxxxx`；不宣称零延迟，不启动脱离请求生命周期的后台写协程。
2. **顺风 `friction` 旁路语义**：
   - 限定于**请求已通过宿主 Schema 校验进入网关**之后（若旧宿主客户端本地拒绝未知顶层字段，模型应使用 `capability="feedback"` 兼容入口）。
   - 主命令（`exec`/`session`/`io`）结果已生成后执行旁路记录：若限流、满库或写库超时失败，**不改变主命令退出码、`IsError`、`Effect` 与原始字节流**，仅在状态行控制尾附 `friction=skipped reason=<code>`。
   - 若原请求带 `request_id`，顺风记录使用派生幂等键 `"piggyback:" + request_id`，避免主命令重试时重复写入摩擦记录。
3. **独立 `feedback/submit` 的 `Effect` 与幂等语义**：
   - 独立提交是有意写操作：参数非法、含私钥、触发限流、满库或权限拒绝（事务未提交）返回 `WithEffect(err, EffectNone)`；若 `tx.Commit()` 结果不确定返回 `WithEffect(err, EffectUnknown)`。
   - 支持 `request_id` 幂等：相同 `(actor, request_id)` 且请求指纹一致时直接返回原记录（`Reused=true`）；指纹冲突返回 `WithEffect(ErrRequestConflict, EffectNone)`。

### 3.2 单一 `seq` 真相、原子事务配额与 `2,000` 硬上限（P1-2）
```sql
CREATE TABLE IF NOT EXISTS ax_observations (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    send_key TEXT NOT NULL DEFAULT '',
    send_fingerprint TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    actor TEXT NOT NULL,
    worker_id TEXT NOT NULL DEFAULT '',
    identity_kind TEXT NOT NULL DEFAULT 'unresolved',
    product_version TEXT NOT NULL,
    catalog_state TEXT NOT NULL,
    signature_hint TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL DEFAULT 'unspecified',
    body TEXT NOT NULL,
    intent TEXT NOT NULL DEFAULT '',
    workaround TEXT NOT NULL DEFAULT '',
    expectation TEXT NOT NULL DEFAULT '',
    hypothesis TEXT NOT NULL DEFAULT '',
    redacted INTEGER NOT NULL DEFAULT 0,
    context_json TEXT NOT NULL DEFAULT '{}',
    traces_json TEXT NOT NULL DEFAULT '[]',
    status TEXT NOT NULL DEFAULT 'captured', -- captured | clustered | accepted | deferred | dismissed | verified
    cluster_key TEXT NOT NULL DEFAULT '',
    loop_level TEXT NOT NULL DEFAULT '',     -- '' | loop1_fix | loop2_simplify
    triage_json TEXT NOT NULL DEFAULT '{}',
    updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS ax_obs_send_key ON ax_observations(send_key) WHERE send_key <> '';
CREATE INDEX IF NOT EXISTS ax_obs_status_created ON ax_observations(status, created_at DESC);
CREATE INDEX IF NOT EXISTS ax_obs_actor_created ON ax_observations(actor, created_at DESC);
CREATE INDEX IF NOT EXISTS ax_obs_worker_created ON ax_observations(worker_id, created_at DESC);
CREATE INDEX IF NOT EXISTS ax_obs_sig ON ax_observations(signature_hint, created_at DESC);
```
- **单一 ID 真相**：不存储冗余 `id` 列，所有对外 ID 由单调主键 `seq` 确定性格式化为 `fmt.Sprintf("AX-F%04d", seq)`（`seq >= 10000` 自然扩展为 `AX-F10000`），并由 `ParseAXObservationID` 反向解析。
- **同一 SQLite 事务内原子滚动配额**（跨并发、跨重启严格生效，取消“单工位终身 20 条”限制）：
  - 若 `worker_id != ""`：过去 `60 秒` 内同 `worker_id` 最多 `3` 条；过去 `24 小时` 滚动窗口内同 `worker_id` 最多 `20` 条。
  - 按 `actor` 兜底（覆盖 `unresolved`）：过去 `60 秒` 内同 `actor` 最多 `6` 条；过去 `1 小时` 滚动窗口内同 `actor` 最多 `40` 条。
- **`2,000` 条硬上限与受保护状态不删原则**：
  - 写入事务内检查当前总行数：若 `COUNT(*) >= 2000`，先在同一事务内按顺序淘汰可回收记录直至 `< 2000`：
    1. `status IN ('dismissed', 'verified') AND updated_at <= now - 30d`（按 `seq ASC`）；
    2. `status = 'captured' AND created_at <= now - 90d`（按 `seq ASC`）。
  - 定期清理和容量回收使用同一规则。关联 Issue 或保有复发来源的记录持续保留；`clustered`、`accepted`、`deferred` 以及未满保留期的记录同样受保护。
  - 若淘汰后仍 `COUNT(*) >= 2000`（未归档保护项已占满硬上限），立即拒绝新写入并返回 `WithEffect(ErrCapacity, EffectNone)`（提示主人归档清理），绝不无限膨胀。

---

## 4. AX03：纯只读 `Self-Context` 契约与 `cursor=0` 边界（P0-3 & P1-3）

### 4.1 唯一双入口
仅保留两个入口共用同一引擎方法 `s.InspectSelfContext(p, in)`：
1. `nodes(action="inspect", id="self", handle?="ch_...")`
2. `exec(capability="collab", operation="self", handle?="ch_...")`

显式恢复任务细节时使用 `exec(capability="collab",operation="self",handle="ch_...",arguments={"include_task_details":true})`。仅对已绑定自身且仍获授权的进程任务返回目录、耗时、退出码、最多120字符命令预览和最近3行文本；单任务预览读取2KiB，帧文件扫描上限256KiB，过大/二进制/不可用回执明确省略并引导 io。已知敏感模式过滤但不承诺穷尽秘密；默认 self/jobs 不读取输出。原始 cursor=0 续读语义不变。

### 4.2 逐对象实时权限重检与 `cursor=0` 诚实续读
1. **实时权限重检（Fail-Closed）**：
   - 先执行 `fresh, err := s.CurrentPrincipal(p)`；若客户端已吊销或数据库查询出错，直接返回错误（绝不伪装成空列表成功）。
   - 对每个绑定在 `worker.ID` 上的 `jobs` / `sessions` / `mcp_jobs`：逐条核对 `row.Actor == fresh.Name && fresh.AllowsNode(row.Node)`（Shell 任务须 `fresh.Grants.AllowShell || fresh.Admin`，PTY 会话须 `fresh.Grants.AllowPTY || fresh.Admin`）；已被撤权节点或撤权能力的任务立即过滤剔除，绝不泄露。
   - 对未读与待回复消息：若 `!fresh.AllowsCollab()`，仅统计并展示 `from_kind == 'owner'` 的消息。
2. **`cursor=0` 安全重读语义（绝不伪造未读游标）**：
   - 引擎不持久记录宿主已接收字节位置，`StreamSlice.NextCursor` 也并非未读起点。因此对活跃本地/SSH 非持久 `job`，`Self-Context` 统一给出 `ResumeCursor: 0`（从头安全重读、幂等不丢帧）；对 `mcpjob-*` RPC/人工等待任务，`HasCursor: false`（使用 `io(id="mcpjob-...")` 无游标查询）。
3. **统一有界分页上限**：
   - `Claims` 最多返回 `12` 项（附 `TotalClaims`）；
   - `ActiveJobs`（含活跃 `mcp_jobs`）最多返回 `10` 项（附 `TotalActiveJobs`）；
   - `OpenSessions`（`persistent=1` 且未请求关闭）最多返回 `5` 项（附 `TotalOpenSessions`）；
   - `AwaitingReplies`（仅 `kind IN ('question','task','review')` 且未回复、未过期）最多返回 `5` 项元信息（`id, from, kind, created_at`，不含正文，附 `TotalAwaitingReplies`）。

---

## 5. AX04：管理端查询、归并导出与评估口径

产品入口已统一为 [Issues](issues.md)，下列 AX HTTP 路径保留供诊断和兼容；不再设置独立的安灯反馈或 Memo 管理页面。

- **权限隔离**：`ListAXObservations`、`GetAXObservation`、`UpdateAXObservationTriage`、`ExportAXObservationsMarkdown` 在引擎层强制校验 `viewer.Admin && !viewer.Delegated`，非管理员一律返回 `ErrDenied`（网关映射为 `403`）。
- **轻量实用入口**：网关暴露 `/api/v1/ax/observations`（GET 列表+聚合统计）、`/api/v1/ax/observations/{id}`（PATCH 归并状态/备注）、`/api/v1/ax/observations/export`（GET Markdown 卡片导出），可由管理脚本或 `curl`/CLI 直接读取，本阶段不造独立重型前端工单页。
- **现场复验**：用既有 `issue/report` 记录现场操作后的 AX 回执。管理员通过同一 AX PATCH 路径设置 `status: "verified"`，在 `notes` 中写入回执编号与结论，例如 `AX-F0123 同节点同场景复测通过`。系统校验关联 Issue 已完成、回执含关单后同节点同类成功调用，代码事项还核对登记的正式版本。通过后回执归入原 Issue。网关回执提供调用证据，原业务场景的结果由复验人说明。
- **归并到现有需求收件箱**：主人可调用 `POST /api/v1/ax/observations/{id}/memo`，提交人工审阅的 `title`、可选 `body/workspace/node/cwd`。使用已有 memo 存储，观察状态为 accepted、`resolution_ref` 回填 memo ID；正文只写来源观察 ID 与显式审阅内容，不自动复制私有报告或轨迹。重复请求复用同一需求；已存在其他结项引用时拒绝覆盖。创建后仍须验证修复与实际基准，不能把立项视为完成。
- **统计口径诚实性**：聚合结果中的 `distinct_actors` 明确标注为独立客户端凭据数，不等同于独立大模型种类；六维评估与双环减法判定由主人/架构师人工完成。

---

## 6. 冻结 Go `engine` API 契约（供 Gateway 直接对接）

```go
// 1. 只读身份解析与 Self-Context (internal/engine/collab_self.go)
type CollabReadOnlyIdentityInput struct {
	SessionKey     string
	CallMeta       map[string]any
	ConvHandle     string
	ExplicitWorker string
}

type CollabResolvedIdentity struct {
	State        string       `json:"identity_state"` // "resolved" | "unresolved"
	Actor        string       `json:"actor"`
	Worker       CollabWorker `json:"-"`
	Confirmed    bool         `json:"confirmed"`
	ExposeHandle bool         `json:"-"`
}

type SelfJobSummary struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"` // "exec" | "rpc"
	Node         string `json:"node"`
	State        string `json:"state"`
	ResumeCursor int64  `json:"resume_cursor"`
	HasCursor    bool   `json:"has_cursor"`
	CreatedAt    int64  `json:"created_at"`
}

type SelfSessionSummary struct {
	ID        string `json:"id"`
	Node      string `json:"node"`
	Mode      string `json:"mode"`
	Cwd       string `json:"cwd,omitempty"`
	CmdSeq    int64  `json:"cmd_seq"`
	CreatedAt int64  `json:"created_at"`
}

type SelfPendingReplySummary struct {
	ID        string `json:"id"`
	From      string `json:"from"`
	Kind      string `json:"kind"`
	CreatedAt int64  `json:"created_at"`
}

type CollabSelfSnapshot struct {
	IdentityState        string                    `json:"identity_state"` // "resolved" | "unresolved"
	Actor                string                    `json:"actor"`
	WorkerID             string                    `json:"worker_id,omitempty"`
	IdentityKind         string                    `json:"identity_kind,omitempty"`
	Handle               string                    `json:"handle,omitempty"` // populated ONLY when ExposeHandle==true
	Lifecycle            string                    `json:"lifecycle,omitempty"`
	ActivityDetail       string                    `json:"activity_detail,omitempty"`
	Role                 string                    `json:"role,omitempty"`
	Summary              string                    `json:"summary,omitempty"`
	ExplicitCwd          string                    `json:"cwd,omitempty"`
	Claims               []string                  `json:"claims,omitempty"`
	TotalClaims          int                       `json:"total_claims,omitempty"`
	ActiveJobs           []SelfJobSummary          `json:"active_jobs,omitempty"`
	TotalActiveJobs      int                       `json:"total_active_jobs,omitempty"`
	OpenSessions         []SelfSessionSummary      `json:"open_sessions,omitempty"`
	TotalOpenSessions    int                       `json:"total_open_sessions,omitempty"`
	UnreadCount          int                       `json:"unread_count,omitempty"`
	AwaitingReplies      []SelfPendingReplySummary `json:"awaiting_replies,omitempty"`
	TotalAwaitingReplies int                       `json:"total_awaiting_replies,omitempty"`
}

func (s *Store) ResolveCollabIdentityReadOnly(p Principal, in CollabReadOnlyIdentityInput) (CollabResolvedIdentity, error)
func (s *Store) InspectSelfContext(p Principal, in CollabReadOnlyIdentityInput) (CollabSelfSnapshot, error)

// 2. RouteTrace 认证后作用域绑定 (internal/engine/route_trace.go)
func (t *RouteTrace) BindAXScope(id uint64, workerID, connScope string, confirmed bool, capability, operation string)
func (t *RouteTrace) SetAXErrClass(id uint64, errClass string)

// 3. AX Observation 采集、管理查询与导出 (internal/engine/ax_observation.go)
type AXAgentReport struct {
	TrustLevel  string `json:"trust_level"` // always "subjective_unverified"
	Kind        string `json:"kind"`
	Body        string `json:"body"`
	Intent      string `json:"intent,omitempty"`
	Workaround  string `json:"workaround,omitempty"`
	Expectation string `json:"expectation,omitempty"`
	Hypothesis  string `json:"hypothesis,omitempty"`
	Redacted    bool   `json:"redacted,omitempty"`
}

type AXGatewayContext struct {
	TrustLevel          string `json:"trust_level"` // always "gateway_observed_partial"
	ProductVersion      string `json:"product_version"`
	ProtocolVersion     string `json:"protocol_version"`
	Actor               string `json:"actor"`
	WorkerID            string `json:"worker_id,omitempty"`
	IdentityKind        string `json:"identity_kind"`
	HandleConfirmed     bool   `json:"handle_confirmed,omitempty"`
	Lifecycle           string `json:"lifecycle,omitempty"`
	Node                string `json:"node,omitempty"`
	ExplicitCwdSet      bool   `json:"explicit_cwd_set,omitempty"`
	CatalogState        string `json:"catalog_state"`
	ExpectedCatalogHash string `json:"expected_catalog_hash,omitempty"`
	ObservedCatalogHash string `json:"observed_catalog_hash,omitempty"`
	ToolsListedAt       int64  `json:"tools_listed_at,omitempty"`
}

type AXTraceEntry struct {
	OffsetMs    int64  `json:"offset_ms"`
	Tool        string `json:"tool"`
	Capability  string `json:"capability,omitempty"`
	Operation   string `json:"operation,omitempty"`
	Node        string `json:"node"`
	Phase       string `json:"phase"`
	ReturnState string `json:"return_state,omitempty"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	ErrClass    string `json:"err_class"`
	WaitedMs    *int64 `json:"waited_ms,omitempty"`
}

type AXTraceWindow struct {
	TrustLevel string         `json:"trust_level"` // always "worker_metadata_window_not_complete_proof"
	WindowS    int            `json:"window_s"`
	Calls      []AXTraceEntry `json:"calls"`
}

type AXOwnerTriage struct {
	Status        string         `json:"status"`
	SignatureHint string         `json:"signature_hint,omitempty"`
	ClusterKey    string         `json:"cluster_key,omitempty"`
	LoopLevel     string         `json:"loop_level,omitempty"`
	Scores        map[string]int `json:"scores,omitempty"`
	Notes         string         `json:"notes,omitempty"`
	ResolutionRef string         `json:"resolution_ref,omitempty"`
	UpdatedAt     int64          `json:"updated_at"`
}

type AXObservation struct {
	Seq             int64            `json:"seq"`
	ID              string           `json:"id"` // AX-F0001
	CreatedAt       int64            `json:"created_at"`
	AgentReport     AXAgentReport    `json:"agent_report"`
	GatewayContext  AXGatewayContext `json:"gateway_context"`
	SanitizedTraces AXTraceWindow    `json:"sanitized_traces"`
	OwnerTriage     AXOwnerTriage    `json:"owner_triage"`
}

type AXSubmitInput struct {
	RequestID           string
	Piggyback           bool
	SessionKey          string
	CallMeta            map[string]any
	ConvHandle          string
	Node                string
	ProtocolVersion     string
	ExpectedCatalogHash string
	CatalogState        string
	ObservedCatalogHash string
	ToolsListedAt       int64
	Kind                string
	Body                string
	Intent              string
	Workaround          string
	Expectation         string
	Hypothesis          string
}

type AXQueryFilter struct {
	Status        string
	SignatureHint string
	ClusterKey    string
	Actor         string
	WorkerID      string
	Limit         int
	BeforeSeq     int64
}

type AXSignatureSummary struct {
	Key            string `json:"key"`
	Count          int    `json:"count"`
	DistinctActors int    `json:"distinct_client_principals"`
	FirstSeenAt    int64  `json:"first_seen_at"`
	LastSeenAt     int64  `json:"last_seen_at"`
}

type AXObservationList struct {
	Total      int                  `json:"total"`
	Items      []AXObservation      `json:"items"`
	Clusters   []AXSignatureSummary `json:"clusters"`
	NextBefore int64                `json:"next_before,omitempty"`
}

type AXTriagePatch struct {
	Status        *string
	ClusterKey    *string
	LoopLevel     *string
	Scores        map[string]int
	Notes         *string
	ResolutionRef *string
}

func FormatAXObservationID(seq int64) string
func ParseAXObservationID(id string) (int64, error)
func (s *Store) RecordAXObservation(p Principal, in AXSubmitInput) (obs AXObservation, reused bool, err error)
func (s *Store) ListAXObservations(viewer Principal, f AXQueryFilter) (AXObservationList, error)
func (s *Store) UpdateAXObservationTriage(viewer Principal, id string, patch AXTriagePatch) (AXObservation, error)
func (s *Store) ExportAXObservationsMarkdown(viewer Principal, f AXQueryFilter) (string, error)
```

---

## 7. 验收矩阵（O01–O12）

- **O01** 双入口最小一句话落盘、单调 `seq -> AX-F0001` 格式化及 `request_id` 幂等重放（相同指纹复用、冲突指纹报 `ErrRequestConflict`）。
- **O02** 旁路失败零干扰与有意提交真实 `Effect`（未提交失败 `EffectNone`，不确定提交 `EffectUnknown`）。
- **O03** 四层物理分栏（`agent_report` / `gateway_context` / `sanitized_traces` / `owner_triage`）及诚实 `trust_level` 标识。
- **O04** 白名单脱敏与敏感模式清洗/拒绝（0 命令原文、0 `RouteDetail`、0 票据/定位符明文；含私钥块拒绝写入）。
- **O05** 认证后工牌级隔离（同 `actor` 下 `worker#1` 与 `worker#2` 轨迹绝不混入；`mux_` 共享桥无确认身份时 `unresolved` 且 0 轨迹）。
- **O06** `catalog_state` 证明边界如实记录，权限拒绝不引导绕过。
- **O07** 同一 SQLite 事务内原子滚动配额（跨重启生效）与 `2,000` 条硬上限（淘汰过期 `dismissed/verified/captured`，保护 `clustered/accepted/deferred`，满库返 `ErrCapacity`）。
- **O08** `Self-Context` 纯只读恢复（不建工牌、不增 `CallSeq`、不触发过期写库、不消费 `queued` 消息；`cursor=0` 安全重读；撤权节点/能力任务实时剔除；SQL 异常 fail-closed）。
- **O09** `Self-Context` 防越权与票据安全（传 `worker="other#1"` 返 `ErrDenied`；`mux_` 无 `handle` 返回 `unresolved` 且绝不泄露任何 `ch_...`）。
- **O10** `feedback/submit` 与 `self` 不创建 `job`、不推进 `RecordCollabProgress` 空转计数。
- **O11** 管理查询、归并更新与 Markdown 导出仅 `Admin` 可用，普通客户端返回 `ErrDenied`（`403`）。
- **O12** 全并发 `go test -race` 与守护进程重启持久性验证。

---

## 8. 附：`v1.2.11` 首次黑盒实测事实核定（`AX-1.2.11-chatgpt5`）

经独立复现核实（`cm_177cfa74f05c`），将首次黑盒体验观察区分为**已核实代码缺陷**与**单独核定项**（不扩大当前 Engine 分支范围，由 Gateway 线或后续专项按边界处理）：
1. **已核实 Gateway 缺陷（归入 Gateway 接入或紧随小修）**：
   - `jobs` 参数过滤只认 `"active"`，传 `"running"` 退化为 `"all"`，且显式 `node="local"` 被折掉；
   - `catalog` 传 `task` 返回 `400 (effect=none)` 前已被 `prepareDispatchCollab` 持久化写入 `role`，违反 `effect=none` 不变量；
   - `jobs()` 列表首行 `id=/state=` 被 `parseStatusHeaderAX` 误判为当前执行任务，掩盖了 `bg_jobs` HUD；
   - `nodes inspect` 404 缺少恢复指引，`catalogHelp` 缺 `collab.wake` 词条。
2. **已知设计行为（非丢信缺陷，优化文案表达）**：
   - 捎带后下一次 `board` 显示 `ack_required=false` 系因果自动回执设计（`state` 仍为 `delivered` 且 `awaiting_reply` 保留）。
3. **单独核定项（不在本轮静默改动）**：
   - `collab/send` 的 `to="*"` 当前为单行入队（首个工位领取即消费），并非扇出全员广播；在未专门核定多工位扇出存储与配额前，不在帮助中宣传为全员广播。

## AX03-C：上下文回退后的工作连续性（真实分支案例）

2026-12-04，原研发会话 chatgpt#3 达到宿主聊天长度上限。主人从前一轮消息创建分支，新的 chatgpt#6 保留分支点前的上下文，却缺失其后约 13 分钟的交互。此期间实际已经完成发布准备 616087e、跨平台权限测试修复 ac23408、发布候选 c65b963，以及 v1.2.14 正式发布（09:40:02Z）。新会话若仅按聊天内容重做，会产生重复发布风险。外部 Git、CI、Release、执行记录和消息并未随聊天回退。

将连续性分为三层：
- Context：宿主提供的文本上下文，允许压缩、回退和丢失，网关不窥探或复制其内部状态。
- Execution：已持久化的执行及外部事实。执行成功不自动等价于业务成功；例如发布必须查询实际 Release，不能只凭 exit=0。
- Task：明确的工作目标、未决义务、交班摘要及下一步动作。职责接续不等于会话身份或授权继承。

### 既有 self 的最小补强

不增加顶层工具、状态机、独立执行账本。沿用 nodes inspect self / collab self 的严格只读入口，在已有 active_jobs、open_sessions、待回执和待回复之外提供：
- recent_terminal：当前工牌最新最多五条有当前权限的本地持久化终态执行回执（非持久 exec 与 RPC），包含任务 ID、原节点、种类、终态、可用退出码、更新时间；more_terminal 指示还有可见记录。终态信息不含命令、stdout、RPC 响应、原生会话身份或其他工牌句柄。
- done_at / done_summary：已有交班事实的有限投影；摘要为智能体自述，并非业务完成证明。

恢复时首先查询 self，再按任务节点和 ID 查询已有事实；有已知请求幂等键时可按已有契约重放同一请求，但不应凭猜测重发有副作用的操作。旧会话与新会话默认隔离。主人明确指定接续关系后才允许有限前任工作事实的投影；不得借此扩大数据授权或迁移身份、句柄、信箱、文件占用。跨会话投影经 Owner 显式指定前任与继任后启用，支持解绑；不转移任务/信箱所有权。

回归：TestAXContinuityCompletedEffectAfterContextRollback 先写真实文件模拟发布副作用，创建同一客户端的新会话，确认旧回执默认不可见、同 request_id 重放不会再次写文件、原始任务绑定不转移；TestSelfTerminalReceiptsBoundedAndCurrentGrants 校验上限、排序、原始载荷隔离和撤销授权后隐藏记录。现有 self 零状态写入、无消息领取回归保持有效。此测试不代表任何任意 shell 命令天然幂等，也不代表远程轻量终端所有执行都已持久化。

管理端「接续前任工作」选择两个独立会话并确认；继任者调用 self 可见 continuity_linked，再通过 exec(capability="collab",operation="continuity") 查询有界、按当前授权过滤的工作锚点与未决义务。不需要刷新五原语 Schema。没有绑定的会话不读取其他工牌；解绑立即撤销此投影。连续性只提供工作证据，不保证任意副作用幂等，也不接管或重启宿主会话。

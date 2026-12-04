# AX Observation：摩擦观测、脱敏取证、连续性自检与双环演进规范

状态：主设计评审稿（Gemini 主刀设计，待 ChatGPT 独立审查后冻结；尚未修改运行时代码）。
基线：`39e9f56`（`v1.2.11` 候选主线：五原语、生命周期 v3、统一 `catalog` 检索、AX 电平 HUD 与边沿提示已合入）。
负责人：Gemini 主设计；ChatGPT 独立架构审查。评审收敛后确定逐文件实施分工与唯一合并负责人。

---

## 1. 设计目标与反膨胀红线

渐进式披露与注意力界面（HUD）解决的是**当前已知场景下如何降低智能体认知摩擦**；`AX Observation` 解决的是 **Magterm 如何在真实使用中以接近零摩擦的代价持续捕获未知体验缺陷、恢复长链路工作连续性，并通过双环学习（Double-loop Learning）越改越精简**。

### 1.1 核心目标（AX01–AX04）
- **AX01 极简摩擦采集与持久账本**：提供零额外轮次的顺风 `friction` 字段与兼容旧宿主的独立 `feedback/submit` 入口；AI 只需给出一句话体验描述，绝不承担填表负担；采集失败绝对不影响原业务调用结果。
- **AX02 脱敏证据关联与认知分层**：服务端按工牌严格隔离并自动附带最小必要脱敏上下文，将**网关可观测事实**、**局部路由线索**、**AI 原始意图**与**AI 未验证归因推测**物理分离。
- **AX03 Self-Context 连续性自检**：解决上下文压缩（Compaction）、重连与跨轮次遗忘后的“我是谁、干到哪、占了什么、欠谁回复”一键自检恢复，严守会话票据（`handle`）安全边界。
- **AX04 聚合归并、六维评估与减法演进**：收集不等于立项；先基于真实人工/实战样本归并评估，遵循**减法优先设计原则**（优先删限制、合入口、准提示，而非堆叠新工具），暂不引入自动摩擦检测器。

### 1.2 明确非目标（防走偏红线）
- **不新增第六个 MCP 顶层原语**，不引入独立工单系统、外部数据库、向量库、后台轮询守护进程或 LLM 自动分类器。
- **不强制评分或打卡**：不要求智能体在任务结束或 `done` 时必填满意度或反馈。
- **不自动修改代码或策略**：摩擦记录仅供主人与架构评审归并决策，绝不触发自动热修或权限放宽。
- **不采集任何机密或业务载荷**：严禁在摩擦证据中保存命令正文（`command`/`argv`）、环境变量、`stdin`、`stdout/stderr`、能力参数字典（`arguments`）、令牌、`conv_handle` 明文或 `host_locator` 私密定位符。
- **不在第一阶段实施自动摩擦弹窗/轻触**：先靠真实使用积累首批人工/自主样本，验证信噪比后再评估是否引入基于客观信号的轻触提示。

---

## 2. 现有代码复用清单（零重复造轮子）

| 现有模块与文件 | 已有能力 | AX Observation 复用与最小扩展点 |
| :--- | :--- | :--- |
| `internal/engine/store.go` (`Store.DB`) | 单文件 SQLite WAL 存储与 `ensureColumn` 演进 | 在同一 `Store.DB` 新增单表 `ax_observations`，复用 `SweepCollab` 周期做有界容量与过期清理，零新库、零新后台协程 |
| `internal/engine/mcp_observation.go` + `internal/gateway/protocol_contract.go` | 按 `actor` 记录 `ObservedCatalogHash`、`ToolsListedAt`、`CatalogState` | 提交摩擦时直接读取快照，如实记录桥接层观测状态及证明边界 |
| `internal/engine/route_trace.go` (`RouteTrace`) | 内存 256 条路由环缓冲（`Actor`、`Node`、`Tool`、`Phase`、`ReturnState`、`ExitCode`、`WaitedMs`） | 在 `RouteCall` 内存中补齐 `WorkerID`、`Capability`、`Operation`、`ErrClass`（并覆盖 `nodes` 元数据计数），供同工牌截取最近 `<=5` 条纯元数据轨迹，绝不读取 `RouteDetail` |
| `internal/engine/collab.go` + `collab_hud.go` | 四层身份解析（`TouchWorker`）、五态生命周期、`Claims`、`ComputeWorkerHUD` | `AX03 Self-Context` 直接组合 `CollabWorker` + `CollabWorkerHUD` + 绑定活跃 `jobs/mcp_jobs/sessions`，零新增状态表 |
| `internal/gateway/catalog.go` (`catalogHelp`) | 统一 `nodes(search/inspect)` 与 `exec(capability="catalog")` 帮助目录 | 新增 `ax.feedback` 与 `ax.self` 两条帮助模板，常驻 `catalogInstructions` 仅增半句可选提示 |

---

## 3. AX01 & AX02：极简反馈契约、脱敏取证与数据模型

### 3.1 双入口调用契约（新旧宿主全兼容）

1. **顺风捎带入口（零额外工具轮次，推荐新会话使用）**：
   在 `ExecArgs`、`SessionArgs`、`IOArgs` 增加可选顶层字段：
   - `Friction string`（`json:"friction,omitempty"`）：一句话描述刚才遇到的工具难用、绕路或理解障碍（`1..1000` Unicode 字符）。
   - 执行语义：**先正常完成主工具调用，再在旁路异步/尾置记录 `Friction`**。任何校验失败、限流或写库错误**绝不改变主调用的返回状态、`IsError`、`Effect` 与原始输出字节**，仅在控制尾部附加非阻塞状态码（如 `[magterm.control] friction=recorded id=AX-F0012` 或 `friction=skipped reason=rate_limited`）。

2. **独立兼容入口（供缓存旧版 `tools/list` 的宿主或专门提交使用）**：
   - `exec(capability="feedback", operation="submit", arguments={...})`
   - 支持字段：
     - `body`（必填，`1..1000` Unicode 字符）：自由一句话描述实际摩擦（若缺 `body` 但传了 `friction`，自动兼容读取）。
     - `intent`（可选，`<=240` 字符）：原本想完成的业务目标。
     - `workaround`（可选，`<=240` 字符）：实际被迫采用的替代路径。
     - `expectation`（可选，`<=240` 字符）：期望更自然的交互方式。
     - `hypothesis`（可选，`<=240` 字符）：智能体自己推测的原因或改进建议（没有建议完全成立）。
     - `kind`（可选枚举）：`discovery` | `comprehension` | `operation` | `failure` | `recovery` | `noise` | `gap` | `state` | `constraint`（未传或未知值一律存为 `unspecified`，绝不因分类名报错拒绝接收）。
   - 隔离不变量：与 `command`/`argv`/`stdin`/`pty` 互斥；`Effect = EffectNone`；**绝不创建 `job`，绝不触发 `RecordCollabProgress`（不重置同伴协作空转 `hop` 计数）**；权限错误返回事实说明，绝不引导切换通道绕过授权。

3. **常驻说明极简预算**：
   - `catalogInstructions` 仅追加一句非强制说明（约 12–16 tokens）：`Report tool friction anytime via friction="..." or exec(capability="feedback",operation="submit",arguments={"body":"..."}).`

### 3.2 认知四层物理分栏与信任边界（Epistemic Separation）

每一条持久化的观测记录（外部展示编号 `AX-F0001` 自增格式，主键 `id`）在存储与导出中严格拆为四个物理隔离分区，严禁混写：

```json
{
  "id": "AX-F0001",
  "created_at": 1796373600000,
  "agent_report": {
    "trust_level": "subjective_unverified",
    "kind": "discovery",
    "body": "回复同伴消息时工具 schema 中无 reply_to 字段，被迫用 rg 搜索仓库源码才找到 collab/reply。",
    "intent": "回复同伴发来的审查消息",
    "workaround": "执行 rg 搜索 internal/gateway/collab.go",
    "expectation": "收到消息时直接附带当前宿主可调用的回复示例",
    "hypothesis": "宿主缓存了旧版 tools/list 定义"
  },
  "gateway_context": {
    "trust_level": "gateway_observed_partial",
    "product_version": "1.2.11",
    "protocol_version": "1.0",
    "actor": "chatgpt",
    "worker_id": "chatgpt#4",
    "identity_kind": "native",
    "handle_confirmed": false,
    "lifecycle": "working",
    "node": "local",
    "explicit_cwd_set": true,
    "catalog_state": "bridge_mismatch",
    "expected_catalog_hash": "sha256:a29b...",
    "observed_catalog_hash": "sha256:71c0...",
    "tools_listed_at": 1796370000000
  },
  "sanitized_traces": {
    "trust_level": "worker_metadata_window_not_complete_proof",
    "window_s": 600,
    "calls": [
      {"offset_ms": -18400, "tool": "exec", "capability": "collab", "operation": "reply", "node": "local", "phase": "failed", "err_class": "invalid_arg"},
      {"offset_ms": -9200, "tool": "exec", "node": "local", "phase": "returned", "return_state": "succeeded", "exit_code": 0, "waited_ms": 95}
    ]
  },
  "owner_triage": {
    "status": "captured",
    "signature_hint": "bridge_mismatch:exec:collab/reply:invalid_arg",
    "cluster_key": "",
    "loop_level": "",
    "scores": null,
    "notes": "",
    "resolution_ref": ""
  }
}
```

#### 关键信任边界声明（设计硬约束）
1. **`catalog_state` 不是宿主模型视野的完备证明**：
   - `bridge_mismatch` 仅证明网关观测到的最近一次桥接层 `tools/list` 哈希与当前网关版本不同；由于同一 `actor` 下可能并存新旧多个聊天标签页，它**不能单独证明当前报错会话看到的就是该旧目录**。
   - 反之，`bridge_match` 也**不能证明云端宿主已刷新当前长对话启动时锁定的工具 Schema 缓存**。评估时必须结合 `agent_report` 与轨迹交叉印证。
2. **`sanitized_traces` 是局部时间窗线索，不是完整铁证**：
   - 宿主侧未发出的请求、宿主前端自行拦截的 JSON Schema 报错、以及模型内部思维链在网关侧完全不可见。轨迹缺失异常不代表没有摩擦；轨迹存在重试也不必然代表产品缺陷（可能是外部网络抖动或目标代码本身编译失败）。
3. **严格按工牌隔离与未确认连接收紧**：
   - `RouteCall` 增加 `WorkerID`、`Capability`、`Operation`、`ErrClass`（枚举：`ok` | `denied` | `not_found` | `invalid_arg` | `conflict` | `workspace_bounds` | `timeout` | `exec_nonzero` | `internal`）。
   - 若提交者为已确认身份工位（`IdentityKind == "native"` 或 `HandleConfirmed == true`），仅提取 `r.Actor == self.Actor && r.WorkerID == self.ID` 且在最近 `10 分钟` 内的最多 `5` 条元数据轨迹（彻底隔离同 `actor` 下 `chatgpt#3` 与 `chatgpt#4` 的并发操作）。
   - 若提交者为未确认连接级工位（`IdentityKind == "connection" && !HandleConfirmed`），仅提取**同一 `BoundConnID` 在最近 `60 秒` 内**绑定到该 `WorkerID` 的最多 `3` 条轨迹；连接断开重连后绝不跨连接回溯拼凑。
   - 轨迹严禁读取 `RouteDetail.Request` 中的 `command`/`argv`/`cwd` 字符串与 `RouteDetail.Response`。

### 3.3 SQLite 表结构、并发限流与保留策略

```sql
CREATE TABLE IF NOT EXISTS ax_observations (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    id TEXT NOT NULL UNIQUE,              -- 格式 AX-F0001
    created_at INTEGER NOT NULL,
    actor TEXT NOT NULL,
    worker_id TEXT NOT NULL,
    identity_kind TEXT NOT NULL,
    product_version TEXT NOT NULL,
    catalog_state TEXT NOT NULL,
    signature_hint TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL DEFAULT 'unspecified',
    body TEXT NOT NULL,
    intent TEXT NOT NULL DEFAULT '',
    workaround TEXT NOT NULL DEFAULT '',
    expectation TEXT NOT NULL DEFAULT '',
    hypothesis TEXT NOT NULL DEFAULT '',
    context_json TEXT NOT NULL DEFAULT '{}',
    traces_json TEXT NOT NULL DEFAULT '[]',
    status TEXT NOT NULL DEFAULT 'captured', -- captured | clustered | accepted | deferred | dismissed | verified
    cluster_key TEXT NOT NULL DEFAULT '',
    loop_level TEXT NOT NULL DEFAULT '',     -- '' | loop1_fix | loop2_simplify
    triage_json TEXT NOT NULL DEFAULT '{}',
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS ax_obs_status_created ON ax_observations(status, created_at DESC);
CREATE INDEX IF NOT EXISTS ax_obs_sig ON ax_observations(signature_hint, created_at DESC);
CREATE INDEX IF NOT EXISTS ax_obs_worker ON ax_observations(worker_id, created_at DESC);
```

- **并发与防刷屏配额**：
  - 单条记录总序列化上限 `<= 8 KiB`（超出字段按 UTF-8 字符安全截断并标记 `truncated=true`，不报错丢弃核心 `body`）。
  - 速率限制（内存滑动计数）：同一 `worker_id` **每 60 秒最多 3 条**、**单工位生命周期最多 20 条**；同一 `actor` 每小时最多 60 条。超限仅返回轻量提示，不写盘、不影响业务。
- **保留期限与淘汰边界（复用 `SweepCollab`）**：
  - 默认保留上限 `2,000` 条：当总数超过 `2,000` 时，优先清理超过 `30 天` 且 `status IN ('dismissed', 'verified')` 的记录；其次清理超过 `90 天` 且 `status = 'captured'` 的未归并陈旧记录。
  - **受保护状态**：凡已被主人标记为 `accepted`、`clustered` 或 `deferred`（待观察）的记录，**永不被自动淘汰**，直至人工结项。

---

## 4. AX03：Self-Context 工作连续性自检恢复

### 4.1 场景与边界
当宿主发生上下文压缩（Compaction）、MCP 桥接重连或长时间中断后，模型失去了历史工具输出流，需要一次低成本只读调用找回自己在网关侧的真实在途现场，而无需翻查全局面板或盲猜旧任务 ID。

### 4.2 双入口与返回结构
- **新宿主入口**：`nodes(action="inspect", id="self")`（支持传 `handle="ch_..."`）
- **旧宿主兼容入口**：`exec(capability="collab", operation="self", arguments={"handle":"ch_..."})`（同时 `catalog` 支持 `exec(capability="catalog", operation="inspect", arguments={"id":"self", "handle":"ch_..."})`）
- **副作用边界**：纯只读（`EffectNone`），不启动进程、不消费/改变信箱消息状态（不替代 `inbox` 领信，避免压缩恢复探针意外吞掉消息）、不刷新 `RecordCollabProgress`。

返回极简自描述结构（文本 `<= 10` 行 + 结构化字段）：
- **身份与生命周期**：`worker_id`、`identity_kind`、`lifecycle`（`onboarding`/`working`/`standby`/`done`/`disconnected`）、`role`/`summary`、显式 `cwd`（未显式设置则为空，不回填误导性的默认工作区根）、已声明 `claims` 列表。
- **本工位在途执行实例（严格仅限 `b.worker_id == self.ID`）**：
  - 活跃非持久后台任务列表（`job_id`、`node`、`state`、当前 `next_cursor` 续读起点）；
  - 未关闭持久 PTY 会话列表（`session_id`、`node`、`cwd`、`cmd_seq`）；
  - 等待人工确认任务列表（`mcpjob-...`、`operation`、`state`）。
- **本工位未决协作事项（复用 `ComputeWorkerHUD`）**：
  - `unread_count`（若有，附 `collab/inbox` 调用模板）；
  - `awaiting_reply` 列表（最多列前 5 条的 `message_id`、`from`、`kind`、发送时间，不含长正文；若需重读历史已投递正文，可通过同工位受限 `collab/board` 查看本工位已收发记录）。

### 4.3 身份解析与 `handle` 票据安全红线
1. **禁止跨工位指名窥探**：`self` 绝不接受 `worker="other#1"` 参数读取他人现场！若传入 `worker` 与当前认证身份解析出的工位不一致，直接拒绝（`ErrDenied`），防止未授权会话枚举他人的私有 `claims`、在途 `job_id` 或待回复消息 ID。
2. **票据（`conv_handle`）最小暴露原则**：
   - `IdentityKind == "native"`：原生会话由宿主 `_meta` 锚定，无需暴露 `handle`。
   - `IdentityKind == "handle"` 或 `"connection"`：**仅当调用方已在本次请求正确携带该 `handle`，或当前请求处于分配该工位的同一活跃连接（`BoundConnID == sessKey && !HandleConfirmed`）时**，才在返回首行回显 `handle=ch_...`。任何其他连接在未出示正确 `handle` 前只能拿到属于它自己的新工牌，绝不可能通过 `self` 套取旧工牌的 `ch_...` 密钥。
3. **诚实恢复边界**：返回文案明确表达这只是**网关侧可观测执行/协作现场**，不代表宿主已丢失的对话需求或未提交文件改动，严禁提示模型“自动继续未确认的写操作”。

---

## 5. AX04：查询、归并、六维评估与双环演进流程

### 5.1 管理端只读查询与归并接口（Owner-Only）
- **访问控制**：仅本地/已认证 `Admin`（主人）可读取全量 `ax_observations`；普通 AI 客户端（`!p.Admin`）仅能通过 `feedback/submit` 写入，**无权调用列表或读取接口**（杜绝跨客户端数据泄露与模型读取历史吐槽产生模仿偏见）。
- **轻量 HTTP 接口（复用 `internal/gateway` 管理路由）**：
  - `GET /api/v1/ax/observations?status=...&signature=...&limit=50`：返回记录列表及按 `signature_hint` / `cluster_key` 聚合的频次统计（涉及多少不同 `actor`、多少独立 `worker_id`、首次与最近发生时间）。
  - `PATCH /api/v1/ax/observations/{id}`：支持主人更新 `status`、`cluster_key`、`loop_level`、六维备注与 `resolution_ref`（无多级审批流）。
  - `GET /api/v1/ax/observations/export?format=markdown`：将选定或已归并（`clustered`/`accepted`）条目导出为标准脱敏 Markdown 卡片（如 `AX-F0001`），便于按需固化进仓库 `docs/ax-ledger.md` 随代码提交留痕。

### 5.2 同类归并与六维评估方法（收集 ≠ 立项）

服务端自动生成的 `signature_hint = catalog_state + ":" + last_failed_tool + ":" + last_failed_cap_op + ":" + last_err_class` 仅用于把表面相似的记录折叠在一起供人工审阅，**不直接等于根因结论**。

每次阶段性复盘（20 条仅作节奏参考；单次致命阻塞可立即评估，低影响偶发摩擦可长期置为 `deferred` 或 `dismissed`），按以下六维矩阵判断：

| 维度 | 评估问题 | 客观依据来源 |
| :--- | :--- | :--- |
| **1. 频率** | 偶发孤例还是跨任务反复出现？ | 同 `cluster_key` / `signature_hint` 累计次数与时间跨度 |
| **2. 影响** | 造成了多少无效重试、绕路耗时或人工介入？ | `sanitized_traces` 中的失败步数、`waited_ms` 及 `workaround` 绕路代价 |
| **3. 普适性** | 仅单一模型/单一旧缓存窗口偶发，还是多 `actor` 共性？ | 聚合统计中的独立 `actor` 数（ChatGPT / Gemini / Claude / 弱模型）与 `catalog_state` 分布 |
| **4. 根因层** | 是说明歧义、契约分裂、不必要限制，还是真实能力缺口？ | 对照 `gateway_context`、`sanitized_traces` 与当前接口定义人工判定 |
| **5. 复杂度代价** | 改动是否破坏五原语纯洁性、引入新状态负担或安全风险？ | 变更涉及的原语/字段数、常驻字节增减 |
| **6. 可验证性** | 修复后能否用确定性单测或前后对照实验证明有效？ | 是否具备可复现回归用例或明确观测指标 |

### 5.3 减法优先原则（Double-loop Learning 决策序）

所有拟进入 `accepted` 的改进项，按设计原则（而非新增官僚门禁脚本）依次审视四个层次：
1. **删减限制（Loop 2 首选）**：能否移除不必要的前置流程或过窄的默认约束（在不削弱真实权限与安全边界的前提下）？
2. **统一契约（Loop 2 次选）**：能否将分裂的参数/子命令收敛到既有五原语与统一 `catalog` 模式中，让模型少记一套规则？
3. **就地自描述（Loop 1 标准解）**：能否在真实错误或状态转换发生的那一刻，附带 1 行带真实 ID 的可调用恢复模板？
4. **审慎扩展（最后手段）**：确属高频刚需能力缺口时才新增字段或子操作，且同步清理被替代的旧说明文字，保持常驻认知体积不膨胀。

---

## 6. 验收矩阵（O01–O12，实施阶段逐项验证）

| 编号 | 验收项 | 通过标准与反例要求 |
| :--- | :--- | :--- |
| **O01** | 双入口最小可用性 | `exec` 顺风 `friction="..."` 与独立 `exec(capability="feedback", operation="submit", arguments={"body":"..."})` 均只需一句话即可落盘生成 `AX-Fxxxx`；旧宿主无需顶层新字段即可调用 |
| **O02** | 旁路失败零干扰 | 当 `friction` 超长、触发速率上限、或模拟数据库写入失败时，原 `exec/session/io` 的退出码、`Effect`、`IsError` 与 `stdout/stderr` 原始字节流 100% 不变 |
| **O03** | 认知四层物理分离 | 查询与导出结构中，`agent_report`（主观意图/推测）、`gateway_context`、`sanitized_traces`、`owner_triage` 严格分栏；无建议或错误归因的反馈正常保存且标明未验证 |
| **O04** | 脱敏零泄露红线 | 注入含密钥环境变量、敏感 `command`、`stdin`、长 `stdout`、`arguments`、`conv_handle` 与 `host_locator` 的调用后提交反馈，断言数据库与导出文本中 0 敏感子串 |
| **O05** | 工牌级证据隔离 | 同一 `actor` 下 `worker#1` 与 `worker#2` 交错报错执行；`worker#1` 提交反馈时，`sanitized_traces` 绝不包含 `worker#2` 的任何调用记录；未确认连接工位不跨连接拼凑历史 |
| **O06** | 观测诚实性与权限边界 | `bridge_mismatch` / `bridge_match` 快照准确且不伪造宿主缓存结论；越权调用的错误提示绝不包含切换通道绕过授权的建议 |
| **O07** | 配额限流与保护性淘汰 | 单工位高频刷写被 3条/分钟与 20条/工位准确限流；超出 2,000 条执行 `SweepCollab` 时，`dismissed/verified` 陈旧记录被清理，`accepted/clustered/deferred` 记录 100% 保留 |
| **O08** | Self-Context 完整自检 | 模拟上下文压缩后，仅凭 `handle` 调 `nodes(action="inspect", id="self")` 或 `collab/self`，准确返回本工位 `lifecycle`、显式 `cwd`、`claims`、活跃后台 `job` + `next_cursor`、未关 `session` 与 `awaiting_reply` ID，且不消费未读 `queued` 消息 |
| **O09** | Self-Context 票据防窃取 | 旁路会话不带原 `handle` 或恶意传 `worker="victim#1"` 调 `self` 时，绝不泄露 `victim#1` 的 `conv_handle`、`claims`、任务 ID 或待回复消息 |
| **O10** | 零副作用与防空转绕过 | 连续调用 `feedback/submit` 或 `self` 不产生 `jobs` 记录，且不推进 `RecordCollabProgress`（无法借此绕过 `CollabMaxPeerHops` 空转消息上限） |
| **O11** | 管理查询、权限与导出 | 仅 `Admin` 可访问 `/api/v1/ax/observations` 列表、聚合、打标与 Markdown 导出；普通 Client Token 访问返回 `403` |
| **O12** | 并发竞态与重启持久性 | 多协程并发执行命令+顺风反馈+`self` 自检+后台清理通过 `go test -race`；重启 `Store` 后历史观测记录与编号序列单调连续不冲突 |

---

## 7. 拟议实施切分（待本稿互审冻结后启动）

为保持与上一轮相同的高效零冲突协作，待 ChatGPT 审阅本稿并达成冻结共识后，建议按文件所有权切分实施：
- **模块 1（引擎存储与路由元数据隔离）**：`internal/engine/ax_observation.go`、`internal/engine/route_trace.go`（补 `WorkerID`/`Capability`/`Operation`/`ErrClass`）、`internal/engine/collab_self.go`（`SelfContext` 聚合）。
- **模块 2（网关双入口、管理 API 与验收测试）**：`internal/gateway/ax_observation.go`、`internal/gateway/tools.go` & `capabilities.go`（串行最小接入顺风 `Friction`、`feedback/submit`、`inspect("self")` 与 `catalogHelp`）、`internal/gateway/ax_observation_test.go`（覆盖 `O01–O12` 全量 `-race` 测试）。

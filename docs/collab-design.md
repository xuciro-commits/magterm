# Magterm · 顺风捎话与多智能体协同架构设计（Collab & Piggybacked Mailbox）

本文档定义 Magterm 在不增加顶层 MCP 原语（严格保持 `exec · session · io · jobs · nodes` 五原语）的前提下，实现 **「主人免中断顺风捎话」** 与 **「多智能体多会话态势感知及协同对讲」** 的底层契约与验收矩阵。

## 1. 核心设计目标与铁律

1. **底层流零污染铁律**：所有捎带口信与同目录雷达提醒仅注入 MCP 文本响应的**网关信封头（Envelope Banner，位于 `exit=...` / `state=...` 状态行正上方）**；严禁写入子进程 `stdin/stdout/stderr`，严禁改变 `io` 的 `cursor / next_cursor` 字节偏移，且在 `encoding="base64"` 或二进制多模态返回时自动暂存至下一次纯文本调用再投递。
2. **三层工位隔离（解决同品牌多开串台）**：支持同一客户端（如同时打开 2 个 ChatGPT 会话、2 个 Gemini 会话、2 个 Claude Code 终端共 6 个并发工位）自动拆分为独立工位（`chatgpt#1`、`chatgpt#2` 等），按工牌精准寻址，不串台、不抢信。
3. **人机零认知负担（在岗工牌制）**：自动合成 `品牌#工位号 + 角色/当前目录 + 实时动作` 的直观工牌，闲置超过 15 分钟自动折叠隐藏。
4. **权限与身份防伪**：发件人身份由网关根据底层鉴权凭证强制盖章（`owner` 主人最高指令 vs `peer:<worker>` 同伴协作留言）；客户端可通过 `DisallowCollab` 关闭同伴互发，但主人指令永远直达。
5. **投递、传输观测与显式签收分离（防断网吞信）+ 跳数熔断**：领取进入 `inflight`，生成工具响应后记为 `delivered`；后续调用产生传输观测，无传输观测且超时的消息可回退重投，主人消息需显式确认或引用回复。同伴连续对话超过 8 跳自动熔断。

## 2. 三层工位身份拆解（Worker Identity Waterfall）

每次工具调用进入网关时，按以下优先级解析唯一会话指纹，并映射为短工牌 ID（`<actor>#<N>`）：

1. **显式工位句柄（Explicit Worker Handle）**：若调用 `capability="collab"` 或工具参数携带已注册属于当前 `Principal.Name` 的工位号（如 `chatgpt#2`），直接命中。
2. **传输层原生会话号（Transport Session Key）**：
   - **本地 `stdio` 子进程桥（`magterm mcp`）**：每个终端窗口启动独立进程时生成随机 `X-Magterm-Worker-Session: stdio_<hex>` 请求头。
   - **Streamable HTTP（本地 `:18781` / `:18780` 及公网盲中继 `/mcp/...`）**：客户端执行 `initialize` 握手时，若未携带 `Mcp-Session-Id`，服务端签发 HMAC 防伪的 `Mcp-Session-Id: mcs_<nonce>_<sig>` 响应头（跨网关重启从持久化绑定恢复）；同一 `mcs_*` 会话内即使模型在上下文压缩后漏传 `handle` 或重调无参 `checkin`，也收敛回原绑定工位而不裂变新号。未绑定身份前的只读探路调用（`nodes` / `jobs` / `catalog` / `collab.board`）直接返回结果，不分配幽灵工牌；该客户端进入已确认 `handle` 模式后，遇到云端连接池新开未绑定 `Mcp-Session-Id`（或剥离会话头）且漏传 `handle` 的写调用时，统一按 `identity=unbound` 拒绝并提示补传本对话原 `handle`（不静默分配重复工牌）。
3. **任务与目录亲和兜底（Task / Cwd Affinity）**：若宿主未回传任何会话头，对于 `io(id=...)` 或 `session(id=...)` 自动继承创建该任务/终端的工位号；其余无头请求按规范化 `cwd` 亲和或归入 `<actor>#1`。

## 3. SQLite 持久化模型（`collab_messages`）

```sql
CREATE TABLE IF NOT EXISTS collab_messages (
  id              TEXT PRIMARY KEY,
  thread_id       TEXT NOT NULL,
  hop             INTEGER NOT NULL DEFAULT 1,
  from_kind       TEXT NOT NULL, -- 'owner' | 'peer'
  from_actor      TEXT NOT NULL,
  from_worker     TEXT NOT NULL DEFAULT '',
  from_role       TEXT NOT NULL DEFAULT '',
  to_actor        TEXT NOT NULL DEFAULT '', -- 目标客户端名，'*' 表示按目录广播
  to_worker       TEXT NOT NULL DEFAULT '', -- 精确工位号如 'chatgpt#2'，空表示该客户端任意活跃工位
  to_cwd          TEXT NOT NULL DEFAULT '', -- 目录广播目标
  kind            TEXT NOT NULL DEFAULT 'steer', -- 'steer'|'task'|'question'|'review'|'contract'|'reply'|'note'
  body            TEXT NOT NULL,
  created_at      INTEGER NOT NULL,
  expires_at      INTEGER NOT NULL,
  state           TEXT NOT NULL DEFAULT 'queued', -- 'queued'|'inflight'|'delivered'|'expired'
  inflight_worker TEXT NOT NULL DEFAULT '',
  inflight_seq    INTEGER NOT NULL DEFAULT 0,
  inflight_at     INTEGER NOT NULL DEFAULT 0,
  delivered_at    INTEGER NOT NULL DEFAULT 0
);
```

## 4. 内置能力契约（`exec(capability="collab", ...)`）

- `operation="checkin"`：`arguments={"role":"前端开发", "summary":"负责二维码与手机页", "claims":["internal/gateway/web/mobile.js"]}` → 返回分配的 `worker`（如 `gemini#1`）及当前同场活跃同伴列表。
- `operation="board"`：返回所有 15 分钟内活跃的在岗工牌（工位号、角色、节点、目录、忙闲状态、软声明文件、未读口信数）及最近协作动态。
- `operation="send"`：`arguments={"to":"chatgpt#1" | "chatgpt" | "cwd:/path", "kind":"review", "body":"...", "thread_id":"..."}` → 校验权限与 8 跳预算后入库并触发实时唤醒通道，返回真实投递机会（`woke_waiter` / `inflight_opportunity` / `dormant_queued`）。
- `operation="inbox"`：确认已收口信并拉取当前队列中的待读口信。
- `operation="wait"`：`arguments={"timeout_s":300}` → 进入待命监听态，在 `yield_ms` 窗口内一旦收到主人或同伴口信 0.1 秒内立即唤醒返回；若窗口到期仍无新信，返回 `state=timeout`，当前监听已结束；如宿主支持独立工具结果，可重新监听。

## 5. 十二项逐条验收矩阵（C01–C12）

| 编号 | 模块 | 验收标准 | 状态 |
| --- | --- | --- | --- |
| C01 | 三层工位拆解 | 同一 `chatgpt` 令牌下两个不同 `Mcp-Session-Id`（及两个 `stdio` 实例）自动分配 `chatgpt#1` 与 `chatgpt#2`，定向发给 `#2` 的口信绝不被 `#1` 抢走 | 已通过（`TestC01_ThreeTierWorkerIdentityAndRelaySessionSplit`） |
| C02 | 协作权限隔离 | 关闭协作开关的客户端调用 `collab.board/send` 返回拒绝且收不到 `peer` 消息，但仍能正常收到 `owner` 主人口信 | 已通过（`TestC02_ClientCollabGrantIsolationAndOwnerOverride`） |
| C03 | 在岗工牌合成 | 未调 `checkin` 的工位自动展示目录与最近命令摘要；调用 `checkin` 后更新角色与 `claims`，闲置超 15 分钟自动折叠 | 已通过（`TestC03_LiveWorkerBadgesCheckinAliasAndIdleFold`） |
| C04 | 同目录防撞雷达 | 两个工位在同目录并发执行命令时自动收到单次 `[magterm.radar]` 提醒，紧接着第二次调用不重复刷屏 | 已通过（`TestC04_CollisionRadarSingleShotAndCooldown`） |
| C05 | 信箱投递与重试 | 领取、响应投递、后续调用的传输观测分开；超时未观测自动回退重投 | 已通过（`TestC05_PersistentMailboxImplicitACKAndLeaseRequeue`） |
| C06 | 字节流零污染 | 捎带口信时 `stdout` 内容与 `io` `cursor/next_cursor` 完全不变；`encoding="base64"` 时跳过捎带留到下次文本调用 | 已通过（`TestC06_ZeroPollutionEnvelopeCursorAndBinarySafety`） |
| C07 | 运行中秒级唤醒 | 正在长耗时 `io` 或 `exec` 等待中的工位收到口信后提前返回口信与当前进度，后台子进程继续跑完不中断 | 已通过（`TestC07_Sub100msEarlyWakeupWithoutKillingProcess`） |
| C08 | `collab.wait` 派单 | 子工位挂起 `collab.wait` 时，Master 工位 `collab.send(kind="task")` 秒级唤醒子工位拿到任务单，严守 5 原语不变 | 已通过（`TestC08_CollabCapabilityFiveOpsAndCatalogStability`） |
| C09 | 8 跳死循环熔断 | 两个 AI 同一 `thread_id` 连续互发第 9 跳时被网关熔断拒绝，主人介入发信立即重置预算 | 已通过（`TestC09_PeerLoopBreakerAndOwnerReset`） |
| C10 | 管理与手机接口 | `/api/v1/collab/board`、`/api/v1/collab/send` 与手机 `/m/api/collab/send` 鉴权及投递闭环通过 | 已通过（`TestC10_AdminHTTPMobileCompanionAndSSESeq`） |
| C11 | 桌面与手机 UI | 桌面「命令与终端」显示在岗工牌与快捷捎话，手机端显示在岗工牌与一键捎话，Playwright 真实浏览器零报错通过 | 已通过（`scripts/routing-smoke.mjs`） |
| C12 | 真机在线实测 | 合入主干发版并热重载本机 `Magterm.app` 后，现场读取当前电脑上正在运行的其他 Agent 工牌动态 | 实测验收 |


### 消息接收事实与主动续接边界（2026-12-04）

连接在线不等于 AI 正在监听。已有挂起调用优先唤醒，其次随在途文本工具结果捎带；否则持久信箱等待后续调用。已投递表示网关生成了响应，并非宿主或模型已读；投递序号之后同一会话再次调用只产生传输观测（界面「已续调 · 待确认」），主人消息仍需要显式 ACK 或引用回复。 同伴消息的传输回执由后续同一会话调用自动记录，初次投递和重投均不要求模型显式 ACK；界面显示已投递而非待手动确认。响应完整写出后的请求取消不回滚投递，写入前取消、短写或写入错误仍回退队列；网关成功写出不代表宿主或模型已读。首次投递与未确认 HUD 提供可直接放入后续调用的 ACK ID 列表，不另设公共原语。纯目录搜索只对已确认身份披露主人有待领取消息，不注册工牌、不消费口信、不改变目录预算。

主人显式请求激活时，已有等待通道优先；没有接收机会时仅允许已核验定位符和真实已注册宿主适配器发起续接，重试不重复提交。主人请求不消耗同伴互助额度；无适配器时只登记待人工激活，已观察后续调用的消息不再重复唤醒。生产版当前没有注册真实宿主续接适配器，不能在空闲 ChatGPT/Gemini/Claude 会话中保证主动推送给模型。


### 本地临时 MCP 连接不是会话

具名本地 MCP 的 `stdio_<16位十六进制>` 标识和现代无状态 HTTP 传输标识不能证明真实会话身份。主人在 #25/#27 明确要求工作执行前注册：原生会话标识自动登记；否则先显式 checkin，后续携带返回的 handle。无身份的新执行或输入返回 identity=unbound / effect=none，不创建 Job 或工牌，不再重复注入成功横幅。只读发现及既有任务的授权续读/停止仍可用，但任务 ID 本身不再证明这些传输的会话身份；读取或复用旧任务不会补写未知归属。禁用跨会话协作不等于禁用自身身份登记，仍禁止同伴消息/定位等权限外操作。旧有稳定连接身份及内部委托执行暂保留兼容；不得以此声称所有旧入口均已迁移。原始执行日志保留。


### 长消息与无损正文（2026-12-05）

取消口信正文 4000 字业务上限与桌面/手机输入框长度上限；非空正文原样保存（含 Unicode、换行、首尾空白）。普通工具结果的顺风正文预算为 32 KiB，超大消息仍排队并由未读 HUD 提示；显式 inbox/wait 每批正文预算 512 KiB，首条完整消息不受该批预算截断。历史分页同样按完整消息边界推进。发送回执长正文标记 body_omitted，仅避免重复回显，原文未删除或压缩；发送方和已获授权接收方均可用 collab/inbox(message_id) 精确读取。HTTP/MCP 单请求仍受既有 4 MiB 报文限制，响应受 16 MiB 传输限制，超出明确报错；跨宿主模型输入限制不受 Magterm 控制。不是无限内存/单报文，也没有实现无限长正文的分块上传协议。

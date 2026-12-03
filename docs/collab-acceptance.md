# Magterm 自适应通信协议：52 项核对及验收

基线：v1.2.9 / 4599ce2。依据用户提供的《Magterm 通信架构设计总纲》（52 项要求、37 个验收场景）。
标记：E=基线已有实现；N=本次补齐（本地代码/自动化验收）；P=部分满足，仍有明确缺口；V=需真实宿主或跨平台验证。E/N 不代表生产版本已部署。没有宿主证据时不得声称可以唤醒已结束的模型回合。

| ID | 状态 | 实现证据 / 剩余约束 |
|---|---|---|
| 01 | E | 通用执行网关，无新增调度系统 |
| 02 | P | owner/peer 共用 SQLite 信箱；独立 system 消息来源尚未规范 |
| 03 | E | 标准 MCP request/response，不依赖服务商事件 |
| 04 | E | 五个顶层 primitive；C08 |
| 05 | E | Client/native conversation/connection/call_seq 分层；C11 |
| 06 | P | native/handle 工牌稳定；无证据时仍为 connection-only |
| 07 | P | native/handle 跨重连及持久化；无有效证据的宿主无法恢复 |
| 08 | P | 原生 ID / handle 可区分；共享 transport 且无 ID 时不可证明逻辑会话隔离 |
| 09 | P | native/handle 与 connection 分离，但现有 worker ID 仍是 SQLite 展示兼逻辑主键 |
| 10 | P | 解析 _meta；ChatGPT native 已观察；其他厂商字段语义仍需实证 |
| 11 | E | ch_ handle、同 actor 校验；C11 |
| 12 | N | collab_task_bindings 持久关联、不可覆盖、重启后恢复；C15 |
| 13 | N | connection-only 降级及 handle 恢复提示；C14/C15 |
| 14 | N | 去掉 cwd 恢复；已确认 handle 不吸收无身份调用；C15。无身份仅能表示临时连接工牌，不保证逻辑身份 |
| 15 | E | From 自动派生，禁止指定；C11 |
| 16 | E | collab/board/send；C08 |
| 17 | P | 指定工牌、客户端、广播寻址已有；当前广播为共享信箱首个符合者领取，不是逐接收者 fan-out |
| 18 | E | body 纯内容；发送者独立字段 |
| 19 | E | reply_to 自动寻址并继承线程；C11 |
| 20 | P | 执行触发有限工作租约及 wait 指引；宿主必须真正发起等待请求 |
| 21 | V | 并行工具调用已实测，未证明所有宿主支持独立继续推理 |
| 22 | E | channel 唤醒，C08；本次保留 |
| 23 | P | wait 返回/超时提示重建，取消回退；跨宿主自动续接与有界退避仍需真实验证 |
| 24 | N | wait 超时/ctx cancel 释放；checkin(listen=false) 主动停止，保留信箱；C14 |
| 25 | N | deliveryMu 串行注册/领取，显式 Wait 先于 exec/io；C12 |
| 26 | N | 取消监听后唤醒正在等待的普通工具；下次文本调用兜底；C12/C13 |
| 27 | N | 五个 primitive 的适用文本结果；二进制/原生内容不污染；C06/C13 |
| 28 | E | native exec/io 提前让出、job 继续；C07；其他代理/持久 PTY 仍需单独验证 |
| 29 | N | 同一信箱、原子领取、claim sequence fencing、优先通道；C12/C13 |
| 30 | E | SQLite 事务提交后 notify；C05 |
| 31 | N | collab/ack、普通调用 ack_ids、reply_to；区分 delivered（待确认）与 acknowledged；C13 |
| 32 | N | inflight/未 ACK delivered 到期重入队；保留原 Message ID；C13 |
| 33 | P | send request_id 幂等与冲突拒绝、ACK 幂等；调用方未带幂等键/模型业务副作用无法保证去重 |
| 34 | P | claim CallSeq 和消息 ID 已有；收件人连续 mailbox sequence / gap 检测尚未实现 |
| 35 | N | 新 ACK 期限、未确认重传、过期终态；旧已投递记录不自动重放；C13/C15 |
| 36 | P | 有界工作 intent、实际 wait 状态、每次适用调用协调；模型自行结束不能直接观察 |
| 37 | N | 有工作租约无监听时增量提示；C14 |
| 38 | N | connection-only/handle 提示；已确认身份缺失不猜测；C15 |
| 39 | N | wait 请求 soft state/有界超时、连接心跳租约；C08/C14 |
| 40 | N | 同工牌同类型提示 60s 限频、正常监听不注入；C14 |
| 41 | N | connection_state、executing、active_waiter、recent_activity 独立字段；C14 |
| 42 | P | 已绑定原生任务/真实 wait/调用时间；宿主原生 shell/纯推理没有会话证据，标记无网关活动/连接未知 |
| 43 | N | 实际连接 lease 优先于调用时间；断开不改逻辑身份；C11，跨宿主重连待验证 |
| 44 | N | 主动结束/超时回收监听，保留身份与未确认信箱；清理闲置工牌跳过待收/待确认私信 |
| 45 | P | 共用 schema/capability guide；真实隧道注册刷新和旧客户端兼容需验收 |
| 46 | E | nodes describe / exec capability，保持 5 primitive；C08 |
| 47 | P | 基线有 catalog_hash/protocol；真实宿主缓存自动刷新无法由网关单方面保证 |
| 48 | N | 增加待确认/已确认/投递中，原有 from/to/reply_to；C13；实际 UI 需验收 |
| 49 | P | 基线有多行工牌/正文，窄窗口视觉回归待验证 |
| 50 | P | Desktop/Web 与 mobile 共用服务端 snapshot，更新显示；菜单栏与真实各端需验证 |
| 51 | N | C01–C15 自动化回归；覆盖优先、取消、确认、重投、隔离、幂等、重启绑定 |
| 52 | V | 基线有 ChatGPT/Gemini 真机记录；本次未部署，Claude 未验证；不可宣布完全通过 |

## 37 项验收场景（保持原顺序）

| # | 验收场景 | 证据 / 状态 |
|---|---|---|
| 1 | 同一会话连续调用 100 次身份一致 | P：C11 模拟重连；100 次真实调用未验 |
| 2 | 同一会话刷新身份一致 | V：真实宿主未验 |
| 3 | 有可靠标识断线重连恢复身份 | E：C11 |
| 4 | MCP 子进程回收重启恢复身份 | P：C11/C15 模拟；真实 Gemini 未验 |
| 5 | 同客户端三个独立对话 | P：基线 ChatGPT 原生工牌；C11/C15 隔离；三个真实宿主对话需验 |
| 6 | 遗忘 handle 安全恢复或未绑定 | N：C15 |
| 7 | 相同 cwd 不错误合并 | N：C11/C15 |
| 8 | 用户→ChatGPT 真实身份 | E：基线实测/C05 |
| 9 | ChatGPT→Gemini 真实身份 | E：基线实测/C11 |
| 10 | Gemini→ChatGPT 真实身份 | E：基线实测/C11 |
| 11 | reply_to 自动寻址 | E：C11 |
| 12 | 线程与回复关系正确 | E：C11 |
| 13 | 连续多条消息不丢、不串线 | P：C01/C06/C12/C13；压力/广播 fan-out 待补 |
| 14 | Wait 与普通命令并行 | E：基线实测/C12/C14 |
| 15 | Wait 未结束时独立模型推理 | V：供应商行为，未证明 |
| 16 | 新消息立即唤醒 Wait | E：C08 |
| 17 | Wait 超时恢复 | P：C08 证明释放、提示续接；宿主持续续接未验 |
| 18 | Wait 取消或断开降级 | N：C12 |
| 19 | 忘记 Wait 的消息及恢复提示 | N：C13/C14 |
| 20 | Wait 与 Piggyback 并发时 Wait 优先 | N：C12 |
| 21 | 长任务提前返回且继续执行 | E：C07 |
| 22 | 工作完成释放监听 | N：C14 显式 stop，宿主未发结束信号仅能依赖超时 |
| 23 | 先持久化再通知 | E：C05/C12 |
| 24 | 重启恢复身份和未过期消息 | N：C15 |
| 25 | 投递中断重新领取 | N：C05/C13 |
| 26 | 重复发送不产生重复消息 | N：C13，显式 request_id |
| 27 | 重复领取/确认不破坏状态 | N：C12/C13 |
| 28 | 检测消息遗漏、乱序、游标失效 | P：ID/claim seq；连续 mailbox 序列未实现 |
| 29 | 过期状态准确 | P：数据库路径已有，新增 ACK 过期与可见性需专门压力验证 |
| 30 | 正常状态不重复注入 | N：C14 |
| 31 | 上下文压缩后逐步恢复 | P：C15 模拟身份遗忘；真实压缩待验 |
| 32 | 新旧 ChatGPT 发现完整 schema | V：本次新增字段需宿主重新加载 |
| 33 | Gemini/其他宿主能力定义一致 | V：真实宿主待验 |
| 34 | 工具升级/重连刷新目录 | P：catalog hash 存在，宿主自动刷新待验 |
| 35 | 工牌准确反映身份/执行/监听 | N：C14/C15；原生宿主命令活动不可冒充 Magterm 活动 |
| 36 | Desktop/Web/mobile 一致 | P：同一 snapshot，真实 UI 未验 |
| 37 | 正文完整、真实署名 | P：既有 UI/原生消息测试；窄窗口多端视觉验证待做 |

## 技术边界及兼容

- 未提供可靠会话 ID 时必须接受 connection-only，不迁移私信；不能保证 AI 在纯推理或使用自己的原生 Shell 时收到 MCP 通知。
- 工作租约是网关的软状态，不是对模型正在工作的证明。显式 wait 为首选，普通文本工具结果兜底，消息持久保留；所有监听仍受现有 MCP yield 上限。
- 新消息 prepared/delivered 与模型 ACK 分离；未确认允许重复投递，按 ID 去重。旧 delivered 不重放。应用级业务副作用不能承诺 exactly-once。
- 网关物理角色切割、离线引导及桌面窗口治理独立于本次通信内核，不在此工作树中修改。
- 不发布、不热重启当前运行的 v1.2.9；真实宿主联调需使用新构建，尤其是独立异步返回、Claude、Gemini 稳定身份和 Schema 刷新。

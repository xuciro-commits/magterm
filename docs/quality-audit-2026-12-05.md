# 2026-12-05 · 新增代码的结构质量审计

基线：`611e58af18914314faf5da9cabe0d0851596dde6`。范围：v1.2.24 至该提交的60个变更文件（+5720/-160）及被修改路径直接依赖的旧代码。不是全仓安全审计。以下50项是可定位的设计问题、语义风险和已确认行为缺陷，不是50个已证实的线上事故；编号为审计证据，不是另建任务系统。修复以公共不变量而非逐条打补丁为目标。

## A · 入口分裂（1–16）：准入、解码、业务动作混在一起

| # | 基线定位 | 坏味道与后果 |
|---|---|---|
| 01 | gateway/tools.go Local | issue/memo 在通用准入之前提前返回，新增能力需要记得复制守卫 |
| 02 | gateway/issue.go issueDispatch | 独立复制身份条件，规则改变后容易漂移 |
| 03 | gateway/memo.go memoDispatch | 与 Issue 重复的 capability/operation/handle/request_id/arguments 信封 |
| 04 | 同上两入口 | 重复的 JSON 默认值、null 检查与错误映射 |
| 05 | 同上两入口 | 重复的返回序列化、structured result、readOnly effect 投影 |
| 06 | gateway/issue.go issueDispatch | alias 展开与通用派发纠缠，失败 JSON 转换被跳过而非立即返回 |
| 07 | gateway/collab.go prepareDispatchCollab | 为检查身份重新解码整个原语，且丢弃解码错误 |
| 08 | 同函数 | 把 nested handle 当备选，却不校验与外层 handle 的冲突 |
| 09 | 同函数 | 对节点列表、io、session 以字符串分支判断 bootstrap，策略不独立 |
| 10 | 同函数 | 五个返回值（三个控制位及错误等）把准入结果和附带投递绑定 |
| 11 | 同函数 | 先 TouchWorker 再判断身份，将身份确认和活动更新耦合 |
| 12 | gateway/issue.go + memo.go | 调 prepareDispatchCollab 只为准入，却可能触发 ACK/投递副作用，返回工牌信息又被丢弃 |
| 13 | gateway/ax_observation.go axFeedbackDispatch | 独立报告写路径在准入前短路，没有与 Issue report 一样的明确准入策略 |
| 14 | gateway/issue.go createIssue / gateway/memo.go memo.add | request_id 冲突校验与覆盖逻辑重复 |
| 15 | gateway/issue.go issueIdentity / memo.add | 同样的身份输入在不同调用方重新组装 |
| 16 | gateway/execution_scope.go | 用 map[string]any 构造稳定作用域契约，调用方只能运行时断言，nil grant 默认 local 未显式呈现 |

不变量 A：业务派发只消费已解码信封；写操作由一个准入函数判定，不从任务 ID 猜身份，不把准入变成消息消费；owner/delegation 权限保持现有明确边界。公开五原语 Golden 不变。

## B · 事实与投影混杂（17–34）：一条事实被 N 次手写复制

| # | 基线定位 | 坏味道与后果 |
|---|---|---|
| 17 | engine/collab.go CollabBoard | 看板 SQL 单独枚举 active state，遗漏 waiting_for_human |
| 18 | 同函数 deadJobs | 再写一套 active 判断，每次看板读反向修改 Worker 状态 |
| 19 | engine/collab_hud.go / collab_self.go | HUD、self、看板各写一套 process/RPC UNION，字段与状态不共用 |
| 20 | gateway/rpc_worker.go | RPC 专属 context 存完整 Worker 而绑定只需 actor/ID；重复 launch/refresh 路径 |
| 21 | engine/collab.go bindTaskWorker | bool create 与 bool running 让建立归属、刷新活动混在单函数 |
| 22 | 同函数 | 已存在绑定重复 INSERT/SELECT；数据库失败静默返回，难区分没绑定与刷新失败 |
| 23 | 同函数 | 内存 task cache 随机淘汰，后台跟踪随机淘汰，非确定性影响复现 |
| 24 | engine/collab.go CollabBoard/ListCollabMessages | 相同24列投影与 Scan 重复 |
| 25 | engine/collab_owner.go OwnerInboxContext | 第三套相同24列投影与 Scan |
| 26 | engine/collab.go ClaimOrInspectCollabMessageByID/GetCollabMessageByIDAdmin | 精确读取再复制同一投影及 bool/int 转换 |
| 27 | engine/collab.go claimCollabEnvelope | 领取使用另一套不完整消息列，状态字段容易遗漏 |
| 28 | 上述 Board/List/OwnerInbox/claim | 四处重复正文预算、数量上限、has_more 判断 |
| 29 | engine/collab.go CollabBoard | Query/Scan 错误吞掉，返回空/部分消息而不是失败 |
| 30 | engine/collab.go claimCollabEnvelope | 多个布尔和整数位置参数表达投递策略，隐式组合可出现不一致 |
| 31 | 同函数 | 领取忽略 Scan/rows.Err/更新失败，可能把错误伪装为无消息 |
| 32 | engine/collab_task_preview.go | TaskDetails 已经选出授权任务，二次逐条查 binding/job，再查 job 读日志；N+1 投影成本 |
| 33 | 同文件 selfTaskTail | IO 读取、截断/UTF8 判断、敏感过滤、行裁剪和状态字符串全部混在一起 |
| 34 | gateway/collab.go collabMultiReply/collabMultiHTTP | 文本提示和正文省略判断分两处；修改结果 slice 还可能改变调用方原始回执 |

不变量 B：一个消息存储投影、一个完整消息分页规则、一套任务运行状态。不同视图只表达筛选和输出预算；不得让视图将查询失败当作不存在。完整正文保存与摘要/读取预算分开。

## C · 观察与结论混杂（35–50）：未证实的事实被包装为准确指标

| # | 基线定位 | 坏味道与后果 |
|---|---|---|
| 35 | capmine/sieve.go Mine | 随机键失败时退化到公开固定 HMAC key，与隐私目标冲突 |
| 36 | 同函数 | maxCandidates 非法输入悄悄恢复默认，而不是说明无效配置 |
| 37 | 同函数 / ScanOptions.Workspace | workspace 用于抑制，但 jobs 查询只按时间；名称含糊，跨作用域总量容易被误读为本项目 |
| 38 | loadTaskBindings | 缺表与数据库查询失败都当无绑定，丢失身份证据无诊断 |
| 39 | countTableOptional | 缺表、失败、取消、真实零条全部返回0 |
| 40 | loadCatalogAndSuppressions | 多个目录读取和扫描错误全部静默，反查失败可伪装为没有现有资产 |
| 41 | Mine / Report.PeakAllocBytes | 结束时进程 HeapAlloc 被称为峰值分配；不是峰值或本次扫描独占内存 |
| 42 | Mine / evaluateAssetMetabolism | 命中统计使用 raw spec 子串，绕过统计使用 RawTarget 子串，两套事实可让一次任务既命中又绕过 |
| 43 | cmd/magterm/capmine_cli.go loadTrackedAssets | 默认资产 RegisteredAtMs=0，旧任务会计入沉淀后复用；未知时间不能称为真实沉淀后命中 |
| 44 | normalize.go extractFileSlot | 只按转小写 basename HMAC，目录、大小写、远端主机差异折叠为同一对象；相似不等于同一 |
| 45 | sieve.go mineVerifiedTransfer | 未绑定的 scope 只到 actor，跨 Job 的同名路径关联可拼接不同会话 |
| 46 | sieve.go mineRepoAndCISnapshot | 同一 Job 同时匹配 repo 与 CI 被计两次，其他 cost 只计一次 |
| 47 | normalize.go / CostVector | spec 字节叫 prompt bytes，jobs 数叫 MCP calls，实际宿主往返和 Token 未被采集 |
| 48 | sieve.go 各 mine* | 240/60/80/75 字节和1/2次省步是常量估算，0人工/等待也不是实际采集值 |
| 49 | sieve.go primaryFamily | 遇到前两个 gh.run_* 同族即返回，不检查后续其他动作；误将混合序列折成轮询 |
| 50 | sieve.go buildViewsAndObjectIndex / evaluateAssetMetabolism | 活任务/非终态用 state != succeeded 当失败；重叠1秒仍折成顺序 burst，推断不应冒充已完成的独立因果样本 |

不变量 C：数据、关联假设、实证分离。每个观测指标说清来源与量纲，未知显式未知；相同输入有确定性结果；未验证证据不升级，不把统计脚本包装成事实证明。样板脚本的真实执行验收与矿工候选等级独立。

## 收口纪律

三类根因对应三刀：A 统一结构化操作入口与身份准入；B 统一邮件投影/完整页预算和任务事实；C 统一离线证据、成本语义与错误传播。每刀单独验收，避免新建公共工具、全局框架和运行时常驻查询。未修完的条目保留明确待办，不把审计写成完成清单。

## 本轮重构落地与验收

- A：`5f9fb7a` / `27bab92`。Issue/Memo 共用操作信封、注册表、身份输入和写入准入；反馈写入共用准入；下游 capability 的业务 handle 不再当作工牌。01–06、08、12–16 已针对审计现象收敛。07 已修正解码错误吞没，但普通原语仍有重复解码。09–11 尚未彻底重构：普通派发 bootstrap 策略、五返回值和 TouchWorker 内部身份解析/活动更新仍耦合。
- B：`185a508`。五类消息读取共用27列存储投影与完整正文分页，领取失败传播；看板/HUD/self 共用任务事实，保留等待人工确认状态；看板只读不再更新运行状态；RPC context 收缩、群发回执不修改原始消息。17–20、24–31、34 已针对审计现象收敛。21–23、32–33 保留待治理：持久绑定与活动刷新、写入错误反馈/缓存淘汰，以及预览查询与文本处理边界。
- C：`a5b438c`。去重证据计数器、数据源读取、统一成本投影；35–50 已针对审计现象修正。报告 JSON 为尚未正式发布的离线 CLI 契约，字段按真实含义改名；历史消费者若自行使用旧字段需调整。全工作区扫描与审核抑制工作区明确区分；现有资产反查限于已使用的仓库 scripts，不谎称覆盖全部 MCP/Skill。对象引用保留路径原样与 cwd 作用域；它只是候选关联，不是同一物理文件或独立执行证据。真实宿主调用数、Token、收益没有测量就是 unknown。结束时堆采样不代表峰值，原 A03 峰值门禁未由该测试证明。

以上是三刀重构的证据，不是50项全部关单。部分修复并不等于彻底消灭所在大函数的所有耦合；尤其不为了行数或完成率贸然改动身份兼容与已派发任务的错误语义。

验收基线：`27bab92`。专项 race（协作/AX/RPC/self/证据反例）通过；完整 `make verify` 退出0，构建、vet、52/52 JS、五原语 Golden、全量 Go、真实接入/实例隔离/浏览器冒烟通过，浏览器0 JS错误。生产库只读扫描 `TestProductionReadOnlySnapshotGate` 通过（测试进程0.432s），仅证明扫描与结束时堆采样门禁。相对611e58a，代码（不含文档与 _test.go）+903/-942，净减39行；新增测试和审计文档不计入生产代码净减。未重启现有网关、未发版。

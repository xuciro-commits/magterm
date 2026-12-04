# 自适应披露：让能力无限扩展，让入口始终简单

状态：主设计评审稿，尚未冻结接口、尚未实现。
基线：5b78c08，正式制品 v1.2.10；依赖 feat/agent-lifecycle-v3 完成并交叉审查。
负责人：ChatGPT 主设计；Gemini 独立审查及生命周期衔接。设计通过后再确定逐文件实施分工与唯一合并负责人。

## 1. 意图和边界

Magterm 是执行网关，不是控制智能体思考过程的工作流引擎。
默认自由、按需帮助：会做直接做，不会做就地教，做错局部恢复，系统能记住的不让模型记忆。
常态无新增说明；每项披露必须对应真实需求、可观察事件或显式查询。
普通使用 Magterm 不应需要翻 Magterm 源码；维修 Magterm 本身不受此约束。
不为弱模型强制全部用户执行入职、监听、交班，不增加权限、审批、强制工作流，不改五原语及执行内核。
权限、身份、幂等、消息归属、凭证、原始数据一致性仍是硬不变量。推荐流程、任务方法、协作声明不是新授权。
网关不知道模型正在思考什么、有没有阅读或接受消息，不推测用户意图，不删除宿主已经载入的上下文。

## 2. 已有基础与具体删减

- tools.go/NewMCPWithWall：初始化拼接 capabilityInstructions、collabSessionInstructions、skillsInstructions、mcpLibraryInstructions、动态墙；nodes 描述重复动态墙。
- wall_harvest.go/BuildWallSignboard：当前最多 20 MCP/28 Skill 名称；动态授权目录参与 protocol_contract.go 的 catalog hash，导致目录变化与 schema 演进混淆。
- capabilities.go/NodesArgs、discoverCapabilities：发现返回完整 capabilityView（含指南）；nodes 默认节点视图也附目录/技能摘要。现有 discover/describe 是显式兼容操作。
- mcp_servers.go/mcpLibraryDispatch：服务器列表不等于工具列表；工具描述需要连接上游 listTools；不能假定冷启动时已经知道所有工具。
- skills.go/skillDispatch：已有授权、分页、正文读取、标准 Skills 扩展及 resources/read；全部保留。
- collab.go/applyPiggybackReply、显式 inbox/wait、statusHeaderLine：已有消息及控制提示；native/二进制结果有独立语义，不能破坏。
- lifecycle v3 尚未合入；不复制其身份、登记、交班、回执状态机。
- 当前实际 ChatGPT 工具 schema 缺 handle/ack_ids/reply_to，nodes 缺 query/id/limit；说明必须有旧 schema 可调用形式。桥接层 tools/list hash 不证明模型所见目录已更新。
- 只删除默认路径中的冗余说明和资源枚举；显式历史接口仍按既有契约工作。标准 MCP Skills 客户端若自行请求完整列表，不篡改标准语义。

## 3. 唯一模型：固定入口 + 就地提示 + 主动发现

无新 daemon、DSL、规则引擎、意图分类器、向量数据库或 LLM 调用。
新增逻辑仅为纯函数/薄 dispatch，复用现有数据与授权；不建立第二份能力注册表。

### 3.1 固定入口

exec/session/io/jobs/nodes 保持五个工具及旧参数兼容。
initialize 仅说明基础操作、长任务续读、统一发现入口及必要的身份连续性。
建议初始中文文案（按真实 schema 适配）：
“使用 exec 执行，session 管理交互终端，io 续读 job，jobs 查看任务，nodes 查看节点。缺能力或使用帮助时调用 nodes(action=search,query=...)；旧客户端用 exec(capability=catalog,operation=search,arguments={query:...})。若返回会话票据，仅在本会话内通过支持的参数继续使用。操作提示随实际事件返回。”
initialize instructions 目标 <=150 tokens（固定 tokenizer 实测），不是五个 schema 的总预算。
nodes 工具描述只含固定能力发现入口；不含动态名称、权限和 Skill 内容。
常规 nodes() 只返回节点、连接与协议摘要及固定发现提示；不主动列出 skills/MCP 完整目录。
资源增删与授权变化不改变核心 tool schema/hash；catalog hash 仅表示真实工具契约。保留现有可观测 bridge 状态，不承诺宿主自动刷新。
检索缺口不在 initialize 中逐一预教。

### 3.2 统一检索契约（评审提案）

首选 nodes(action=search,query?,kind?,node?,limit?,cursor?)；nodes(action=inspect,id?,operation?,node?)。
兼容入口 exec(capability=catalog,operation=search|inspect,arguments={...})；复用同一 catalog dispatch，不能启动 shell、创建 job、改变身份或增加写权限。新 capability 是内部只读路由，不是第六个原语或新的授权模型。
旧版 nodes 已有 action/capability/operation/uri/cursor，可保留原路径；不得要求宿主升级才有帮助。
任意入口必须先使用真实 Principal 与现有访问控制。新入口不能成为绕过节点或共享 MCP/Skill 权限的路径。
query 为空：有效条目 <=15 且输出预算允许时列简短全集；否则分类计数+少量候选+继续方式。不全量列举服务器上未发现工具。
query 非空：默认 5 项，limit 1..20，确定性排序；同义词、名称精确匹配、描述关键词优先，必要时再加 BM25（先基准，后决定）。无匹配明确提示改词、分类浏览或展开服务器，不捏造候选。
kind 可省略，筛选 builtin / mcp / tool / skill / help；node 可省略但仍过滤授权；分页基于固定排序与查询绑定，授权/目录变化时明确重新搜索。拒绝超长 query/无效 cursor。
搜索结果只含 kind、稳定 id、标题、短摘要、可用性、必要 node 与下一步入口；不含完整 schema、Skill 正文、环境变量、令牌或上游连接秘密。
inspect 单目标：帮助 -> 最小调用示例；内置能力 -> 精确 operation schema；MCP server -> 分页工具摘要；MCP tool -> 单工具 schema；Skill -> 元信息和读取 URI。Skill 正文仍由现有 skills/read 或 resources/read 获取，不能混进搜索结果。
稳定 ID 按 kind 命名空间区分；MCP tool 用 server ID + operation 的无歧义编码；Skill 用现有 URI；help 用语义 key 如 collab.reply、job.resume。不能用展示名作为全局唯一 ID。
分页的最终集合不漏已知授权条目；查询 top5 只是排序推荐，不是永久隐藏。无缓存、不可用、权限拒绝、未发现必须分别表达。
初始建议预算：query <=512 字节；摘要 <=120 Unicode 字符；默认 5 项；搜索所有呈现字段合计 <=4 KiB（不含 MCP 传输框架）；最多20条也受该预算，超限分页。单条详情沿用现有 schema/Skill 传输上限；过大明确使用既有分页/资源读取，不无声截断可调用 schema。
MCP text 与 structuredContent 不重复堆砌大段描述；验收按真实宿主最终可见字节/token 双重测量。

### 3.3 上游发现与缓存（重要）

初始连接、空闲和普通 exec 不启动所有上游 MCP，不读全部 Skill 正文。
已有本地授权服务器名称/节点和 Skill frontmatter 可立即检索。仅在显式 inspect 或搜索确有需要时，通过现有 withMCPServer/listTools 发现上游工具。冷目录的工具级覆盖率未知，应返回 coverage=partial、未展开服务器计数及继续入口；不能声称全库无匹配。
候选服务器按已知名称/描述/别名相关度优先；一次 search 远端探测有界（初始建议最多2个服务器、每个有界页数与总体等待，遵循已有 15s 让出/超时机制；无法安全让出时直接返回部分结果与 inspect 入口）。不为找一个工具 fan-out 80 个连接。
允许显式浏览任意获权服务器；上游分页不被本地 top-k 截断。
如确需缓存，只缓存已有工具摘要，不缓存秘密/整份 schema/Skill 正文；key 为 server ID + revision + node + 实际上游授权范围；每次查询和 inspect/invoke 重检授权。配置改动、删除、撤权、list_changed（若支持）使缓存失效；TTL 与容量上限须明确，禁止后台定时全量扫描。无法证明跨用户共享安全时按 principal 隔离。先实现最简缓存，不额外持久化/迁移表。
检索失败不能悄悄调用工具或执行命令。搜索结果不构成授权。

## 4. 事件矩阵（真实触发，不猜测意图）

优先级：当前阻塞/失败恢复 > 新到达消息 > 活跃长任务 > 当前生命周期缺项 > 新同伴提示。
稳定状态不反复提示；同一真实事件最多一个简洁模板，批量收信共享一个模板/带消息 ID 列表。不同重要事件不得因预算被吞掉：可合并提示并显示待处理计数与显式查询入口。
预算建议：单条短提示 <=160 Unicode 字符；多事件合计 <=512 字符，实际身份/消息/游标与错误不裁掉。若真实 ID 使模板变长则保留完整调用；不裁业务输出、不裁原始消息正文。
提示是可信网关生成的操作模板，不从 peer 正文、shell stdout 或外部文档拼接可执行命令。消息本身是数据而非主人授权。

| 触发 | 最小动作 | 何时消失/重现 |
|---|---|---|
| 新工牌且登记确实有用 | 可选 task 或已有 checkin 示例 | 完成后消失；未登记最多3次衰减，遇真实协作需求可重现；纯查询不阻断 |
| 身份票据变更/恢复必要 | 使用实际 handle 的可调用路径 | 身份已稳定不再解释；原身份不能被另一会话借用 |
| 新 mail 实际投递（含 inbox/wait） | exec(capability=collab,operation=reply,arguments={reply_to:真实ID,body:"..."}) | 每批一次；新消息重现；旧顶层参数仅可选 |
| kind=task 邀请 | 同一回复入口说明接受/拒绝/阻塞 | 回复后停止；不自动接受 |
| 有待领 mail 但原生结果不能带正文 | inbox 的简短提示（仅在安全的元数据/控制块） | 没有待收即消失；不可宣称宿主看到元数据 |
| 真实 job 首次让出 | io(id=真实ID,cursor=next_cursor) | 已知 job 续读不重复教；恢复上下文后可按 job.resume 查询 |
| 同显式目录新同伴/变化 | 相关工牌、声明的任务/路径 | 边沿触发；非工作路径不误报；不假称 shell 写集合已识别 |
| Wait 结束/失败且有明确监听意图 | 一句可选择续开/普通调用领取 | 主动工作结束或不支持并行时不反复要求 Wait |
| 未知 capability/operation/缺命令 | 精确 inspect 或 search 指引 | 只在能确认错误类型时提示；不把正常业务错误当缺能力 |
| 权限拒绝 | 说明真实拒绝原因/合法可用入口（若有） | 不建议改通道绕过权限，不自动重试可能有副作用动作 |
| 缺必要参数/无效 ID | 缺项和合法格式/当前 help key | 纠正后消失 |
| 人工等待 | 实际 job ID、io 续接 | 不自动唤醒宿主，不重复提交 |
| 显式 done/结束 | 交班回执，释放既有声明 | 不根据 idle/超时伪造完工 |
| 正常成功 | 无额外说明（保留已有状态/结果） | 恒定 |

不得将命令 stdout 里的字符串解释为状态或生成控制事件。事件来源是已解析的网关结构化状态、受信任的 dispatch 错误和生命周期事实。
复用现有 envelope 及 statusHeaderLine 解析约定，不打散 stdout/stderr 字节；MCP native content/structuredContent 保持原样，优先独立元数据。是否可增加独立 text content block 由原契约及宿主测试决定；不能为了可见性破坏二进制/typed result。若宿主不显示元数据，保留显式 inbox/help，列为真实限制，不能假装通知已送达。
无需另做持久提示数据库；已有会话/消息/job 状态足够，临时去重有界；重启后必要提示可再出现，不用复杂持久去重来换零重复。

## 5. 操作示例：知道就跳过，不知道就照做

普通命令：保留 exit/job/worker 状态与原始输出，不附手册。
收到消息：可信控制尾部示例
  回复：exec(capability="collab",operation="reply",arguments={reply_to:"cm_实际",body:"..."})
无需先查源码、先读指南、先发 ACK；引用回复本身保留原来的确认语义。
陌生能力：search("编辑 Excel 表格") -> 最相关可用条目 -> inspect(实际 ID) -> 现有 invoke/read。
已知操作：直接调用 exec / session / io / 原有 capability，不要求先 search/inspect。
高级帮助：inspect("collab.reply") 返回一条调用与必要边界，不返回整个协作手册。
任务交班：优先使用当前 v3 已验证路径，若宿主缺快捷字段则用现有能力路由。未实装/未验证的路径不得出现在真实指南中。

## 6. 防走偏与明确非目标

- 不新建第六原语、披露编排器、语义代理、强制 SOP、审批系统、AI 任务调度器。
- 不把 90s 活跃窗口描述为“正在思考”；不把连接在线/待收/唤醒混为同一状态。
- 隐式 ACK 只代表可验证传输因果，不能证明模型已读、理解或接受；后续并行调用不能确认尚未送达的响应。UI 保留事实区别，任务承诺由模型显式回复。
- 不从任意 shell 语法猜完整写集合，不把启发式碰撞检测变成安全边界或普遍拦截。既有权限照常生效。
- 不强制先查帮助、先入职、开启无限 Wait；缺能力才检索，用户允许直接调用。入职/交班是协作便利，不是通用执行前置授权。
- 不把 Skill 里的业务建议提升为网关强制规则；Skill 读取保持来源标识和原始内容。
- 不将未知工具结果伪装成完整检索。任何排名都允许展开、改词、浏览；不存在可用能力要如实告知。
- 不为省轮次牺牲副作用安全、授权、字节保真与明确回执。
- 不把新版 schema 发给桥接层等同于模型已经看见，兼容模板必须用当前宿主可调的真实形式。

## 7. 实施及验收（评审后冻结）

先完成生命周期 v3 互审，核对基线与实际状态/字段；不并行修改同一文件。
A（拟 ChatGPT）：稳定 instructions/schema、统一 catalog search/inspect、已有权限/元信息路由复用、缓存与兼容路径、目录 hash/检索专项测试。
B（拟 Gemini）：在 v3 基础上统一事件提示、状态/回执语义、原生结果兼容、事件边沿和重复提示测试。tools.go 等交叉文件由唯一负责人串行接入；设计审查后确定实际文件清单。
C：交叉审查，真实旧宿主+新会话 smoke、弱模型盲测、全仓回归；指定唯一合并发版负责人，不先发布半截方案。

验收集 D01–D18（当前均为待实现、待测试，不是已通过）：
D01 五工具名称/旧参数与历史显式路由保持兼容；D02 固定 schema hash 不随授权资源增减改变；D03 initialize/nodes 不枚举全文、不启动上游，普通 exec 额外提示为零；D04 已知工具直接调用，不强制 discovery；
D05 小目录空查询全集且预算内；D06 大目录 top5、稳定排序与分页完整；D07 精确/中英文别名/无结果/冷目录部分覆盖；D08 跨用户/节点/撤权/配置修订/cursor 不泄露目录与 schema；D09 冷搜索有界探测、无空闲轮询，失效可恢复；
D10 旧 schema 的可执行保底与新 schema 共用契约；D11 收信/任务邀请/显式 inbox/wait 的准确 ID 模板与 ACK/接受分离；D12 真实 job/cursor、无副作用重跑；D13 入职提示有界、登记后消失、普通查询自由；D14 同伴边沿、Wait 退避、退出和错误恢复不误报；
D15 原生/二进制/stdout 字节契约、peer 文本不被当网关指令；D16 并发/重启/授权变化下不误投、不伪造读/完成状态；D17 真实宿主可见性（新旧工具目录、文本及 native 元数据，记录限制）；D18 对比基线实测质量/成本。
D18 具体实验：固定任务集+真实目录，至少20个普通命令、10个消息/任务邀请、10个长任务/错误恢复、30个中英文工具/Skill 查询（含歧义、冷目录和权限拒绝）。分别强模型/可用弱模型独立无先验运行，记录模型版本、样本数、失败、命中@5、完成率、额外调用数、真实可见 tokens、网关源码访问。普通使用不需源码；真实维护任务排除。未获得弱模型或宿主访问则明确未验证，不用模拟结果冒充。
初始目标：instructions <=150 tokens；普通稳态控制提示0字符；基线总可见 token 降低目标45%（测量后确认，不裁必要 schema）；已知索引查询 recall@5 目标>=90%，有权完整浏览可达率100%；已知事件/正确 ID/授权及字节不变量测试100%；弱模型任务成功率不低于基线，常见操作发现额外轮次中位数<=2。入职指标只对需要协作的场景统计，不强迫纯查询。报告原始数据和最差例，不用平均数掩盖失败，不为满足 token 数字删必要帮助。
正式发版前 go test ./...、make check、专项 -race、真实宿主/节点 smoke；历史基线失败单列并说明，不虚报全绿。

## 8. 当前审查待决

- 旧 schema 的 catalog 能力入口是否为最小改动；已有授权/路由能否无副作用复用；稳定 ID 具体编码和 cursor 绑定实现。
- 冷目录如何给出可证明的覆盖范围和有界探测；是否无需缓存即可满足真机性能，避免过早实现复杂 BM25。
- 生命周期 v3 的隐式确认、入职门禁、done 及当前提示契约是否已满足上述不变量。
- 默认 nodes() 是否存在第三方脚本依赖原附加目录；如有，保留显式兼容选项而非破坏消费方。
- 原生结果没有可见控制区时的真实宿主能力与限制。
待 Gemini 逐条审查并修订后冻结。本文不授权立即发版或改变生命周期 v3 已冻结范围。

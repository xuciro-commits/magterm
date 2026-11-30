# Magterm 产品与架构总纲

本文是长期产品定位、边界与设计原则的权威来源。当前实现以代码、候选 SHA 与真实验收为准；下述 Unified Execution Fabric 是评审目标，不是已实现的 Relay。内部契约见 [Execution Contract v1](execution-contract.md)，主动接入见 [Relay RFC](relay-architecture.md)，交付状态见 [roadmap.md](roadmap.md)。

## 1. 产品定位

**Magterm — Universal Execution Gateway for AI（面向 AI 的通用执行资源网关）。**

Magterm 让用户在自己拥有或获准使用的真实计算环境中执行任意兼容 AI 的工作，不要求把模型、数据、工具和机器绑定到同一厂商。Agent 持有智能与决策；Gateway 持有身份、授权、发现、执行路由和审计；Terminal 持有真实 OS 进程与执行证据。

本轮架构方向称为 **Unified Execution Fabric（统一执行资源网络）**。Relay 是主动接入的网络模块，不是独立产品，也不是网络技术本身的原创发明。创新目标是模型无关、接入无关、能力可发现、授权可撤销的统一执行语义和低心智负担的产品体验。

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
Access           Local backend | SSH backend | Endpoint backend
                 IPC            SSH channel    Relay / HTTPS
                         |
Execution        原生 Executor / 免装 SSH 监督器 / Endpoint
                 电脑、服务器、容器、边缘、NAS、工业计算环境
```

部署角色：Controller（AC，控制台）内嵌本机 Endpoint；独立 Endpoint 是轻量执行端；Relay 只承载不可信网络中的密文字节流，拥有易失路由状态但无持久业务权威。Local、SSH、Endpoint 是后端适配，Relay 是 Transport。保留现有 HTTP 网关代理等兼容路径，不因目标架构删掉正在使用的能力。

五概念正交：Node 是稳定资源身份；Transport 是通信；Executor 是原生执行；Capability 是真实能力；Policy 是有效授权。身份不随接入方式变化，绑定必须经验证；任务不能仅因换路由被重放。内部七操作、状态和 K1–K10 不变量统一以执行契约为准。

## 3. 用户无心智负担

| 主视图 | 用户关心什么 | 主要操作 |
| --- | --- | --- |
| 智能体 | 谁在使用 | 接入、连接证据、启停、授权、必要时重启 |
| 终端 | 在哪里执行 | 添加机器、邀请接入（规划）、按需状态、目录范围、权限 |
| 资源库 | 有什么能力 | MCP、Skills、Programs 的发现、启停、分配、版本、详情 |

Workspace 是路径/项目作用域，默认 ~，不是节点或额外主导航。运行观测提供任务、会话、路由、日志和诊断；设置包含更新历史。导航始终可到达，次级信息折叠；不在首页堆说明。Cua Driver 属于资源库。

默认 Auto 静默是**授权后的执行体验**，不是授权方式。用户通过确定性控制面配置节点、路径、资源与 OS 权限，底层裸 API 默认最小授权不扩大；宿主仍可要求确认。技术工具说明保持简洁，不靠提示词实现安全，也不绕过宿主确认。长期自有设备首次明确信任控制台、以后单点管理；临时协助首次确认执行范围、期限、账户和退出方式，默认两小时、禁止提权、禁止自动授予所有智能体；Ctrl+C 或结束协助撤销。无可信制品或无法执行本地硬约束则不可进入严格临时模式。

Terminal Card 只表达身份、连接/剩余期限、真实延迟、硬件摘要、按需遥测、管理员权限和必要操作。未知指标显示未知，采样注明时间；不展示 NAT/心跳等网络黑话。细节及诊断按需展开；断线不等于停止。历史任务不因临时节点消失而删除。接入失败与未知状态要可操作、可解释，不以绿色状态掩盖证据不足。

## 4. 接入、授权与安全

节点接入、智能体授权、资源授权、OS 权限是独立事件。有效权限 = Controller Grant ∩ Endpoint Owner Policy ∩ OS 权限 ∩ 能力。长期设备可由所有者首次委托控制台；临时租约独立、限期、默认不自动继承旧 wildcard；撤销先拒绝新请求，再处理进程、连接与清理，保留未知结果与历史。完整 Shell 等价于 OS 账户权限，目录/程序白名单不天然是 OS 沙箱；sudo 开关不等同于阻断普通 Shell 直接提权。网关不主动向模型交付连接密钥。

本地宿主接入保持一键写入、原位配置、备份、陈旧检测、行内重启、手动配置兜底。只管理 Magterm 写入的逻辑条目：Before/Applied/Current 三方比较，冲突保留用户修改，写入失败回滚；旧接入无证据则保留宿主配置并撤销令牌。Codex 只修改标记区块；Gemini 私有库按已知结构和行处理，不批量修改宿主启用/沙箱偏好。卸载撤回自身服务和配置、按用户选择保留数据，不保证清除其他软件缓存。

后台桌面操作优先 AX，不抢占鼠标、不自动降级前台；OS TCC 和网关授权分别核实。中继双向身份认证及端到端保密为硬边界，Relay 不具备执行权。详见 RFC 与契约。

## 5. 统一资源模型

| 类型 | 本质 |
| --- | --- |
| MCP | 可调用结构化能力 |
| Skills | 工作方法及附属文件 |
| Programs | 终端实际程序 |

三层所有权：Agent 自有、网关共享、终端自有；项目横切。统一身份、来源、位置、授权及发现，不强迫物理存储归一。仅用户主动触发时扫描已知客户端配置/选定项目/授权终端；预览、重新读取指纹、选择导入；同来源去重，不静默覆盖，导入默认关闭、不自动分配。未知配置标记 blocked，Programs 原地发现。源变化允许显式审阅更新；同名保留各自身份。分配 Skill 不授予 Shell 权限。终端资源只经已有权限与执行契约接入。

## 6. 稳定公开协议与证据

五原语 exec / session / io / jobs / nodes 保持现有 Protocol 1.0。冻结两种审批配置的真实 tools/list 名称、描述、Schema、注解和 SHA256；普通升级、资源/节点变化及内部契约重构不改锁。确需不兼容变更才制定新版本及迁移。内部 Execution Contract v1 和 Relay wire version、产品版本、资源 revision、运行制品指纹各自独立。

动态能力仍使用 nodes(action=discover/describe/mcp/*/skills/*) 与 exec(capability,operation,arguments)；现有公开入口不变。MCP 原生类型化结果、标准取消与会话语义保留，不将 JSON-RPC 当 Shell 文本；Skills 使用 [SEP-2640](https://modelcontextprotocol.io/seps/2640-skills-extension) 与兼容读取，读取不证明激活。连接复用、超时、阈值与资源限额以代码为准。

协议目录改变才发送标准 tools.listChanged/notifications/tools/list_changed；无推送能力的无状态 HTTP 不声明推送。桥接实际目录匹配不证明宿主缓存刷新，旧宿主可能需要手动刷新。证据依次区分配置、发现、实际鉴权、响应传输、模型可见与宿主操作闭环；历史成功不代表当前在线。不能用协议测试替代真实宿主验收。

## 7. 保留已有子系统的行为

以下是当前主干已经实现的子系统契约，不等同于已正式发布；后续接入新后端必须复用它们，不复制新任务/授权/资源体系。

### 通用 MCP 调用生命周期（0.8.8）

共享 MCP 的工具调用复用五原语：exec 可后台或按 yield_ms 平滑让出（默认 15 秒），io 以 mcpjob ID 读取完整的类型化结果、发送取消，jobs 同时列出 RPC 与终端任务。调用缺省 600 秒，timeout_s=0 或 background 无显式期限；初始化及工具发现仍有独立短超时。RPC 不伪装成 PID/PTY，完整结果以单个快照交付，cursor 0 获取、cursor 1 表示已消费。SQLite 保留任务状态、结果与 request_id 指纹；仅保留最近有限的完整结果，旧任务身份仍可去重。重启后未完成 RPC 标为 interrupted，不自动重放。取消或授权失效尝试发送标准 cancellation，并关闭失败会话；远端可能已经产生副作用，不能承诺回滚。调用结果读取核对调用者、节点、授权及配置版本。

MCP 配置支持独立工作目录和环境变量、Bearer 更新；凭据值不从管理列表回显。编辑必须先停用，按 revision 乐观检查，原授予不延续到更新后的配置，连接按 revision 隔离。任务管理 API 和原任务界面统一展示两种任务，RPC 结果独立呈现，不伪造 shell PID、退出码或 stdout/stderr。来源发现迁移字面量 env、项目 cwd 及 Codex env 子表；未知字段或宿主变量引用不静默丢弃。HTTP MCP 支持显式可信 issuer 与已注册 public client OAuth：验证标准资源/授权服务器元数据、资源参数、PKCE S256、一次性五分钟回环回调。凭据保存在 0600 私有数据库（不是独立加密保险箱），配置修订隔离授权，刷新序列化及 CAS 防止旧凭据覆盖；401 不自动重放工具请求；解除本地连接不承诺远端撤销。动态客户端注册、client secret、挑战自定义 metadata URL 和宿主 OAuth 迁移后续按真实服务补充。

### 统一资源运行态

CUA 与共享 MCP 共同使用 Runtime 的类型化租约身份（调用者、资源、节点、传输、配置 revision、内部运行代次），每租约串行调用，保留同一 CUA AX 会话的 token 语义。CUA 二进制真实路径、大小、修改时间改变时不复用旧连接，这不是签名证明。共享 MCP 依旧使用配置 revision 和 SSH 配置代次。明确撤销/关闭/删除时取消活跃 RPC、拒绝旧租约排队请求、回收连接；不承诺撤销远端副作用。仅管理员通过已有资源列表查看内存运行态、排队数、真实握手 ServerInfo 与协议版本、最近调用结果；不暴露内部身份摘要、环境变量或凭据。不启动资源仅为刷新界面。CUA CLI Schema 与后台 broker 白名单保持现有边界，暂不改变其同步调用契约。

### 资源版本与更新

Skills 保持资源 ID；非内置资源停用后可更新，手动导入目录须保持名称一致，来源绑定资源仅从发现入口更新。每次提交原子保存原始字节与清单、替换当前文件及 manifest、递增 revision、清除分配；历史保留最近五个完整快照，单快照仍受 512 文件、16 MiB 限制。历史快照仅供管理员查看清单和回退；回退生成新 revision 和 URI，不复活旧 URI 或旧授权。删除技能级联删除历史。内置技能仍随产品发布管理。来源更新重新扫描、验证源指纹及当前 revision，显式确认后更新原 ID；失败保留旧配置。不支持的来源保持 blocked，不被已有记录覆盖。MCP 来源更新必须停用、无 Bearer/OAuth、所属终端不变，完整替换已发现配置（不混入旧 env），清空授权、探测状态与旧租约。MCP 配置历史保留最近五份结构快照，配置编辑、来源更新、OAuth 配置/解除和回退均在同一事务中归档旧 revision。保存名称、节点、传输、程序与目录、参数数量、环境变量名称、HTTP origin 和是否曾有认证，不保存参数值、完整 URL、env 值或 OAuth/Bearer 凭据。安全回退要求停用并解除 OAuth，重新输入历史参数和环境变量及匹配 origin 的完整 URL；验证程序可用性，清除当前 Bearer、分配、探测状态及旧租约，生成新 revision。不是逐字节恢复含敏感值的旧配置；手动编辑或回退后标记来源已偏离，重新发现可审阅更新。普通编辑修改 HTTP 地址时必须显式清除或重新填写原 Bearer。删除资源级联删除历史。

## 8. 工程、发布与升级

先收口当前修改形成可回退基线，再评审契约；逐阶段验证 Local/SSH 行为、身份迁移、Endpoint、Relay、交互及实机。第一阶段不动现有 SQLite nodes 表，不重写 Shell/PTY/ControlMaster/BusyBox 监督器。临时节点内存登记，持久历史独立；长期身份按兼容映射渐进迁移，详见执行契约。

一个功能一个可独立验收提交。保持真实署名、明确暂存路径、用户数据、旧授权和公开协议；不为抽象造框架，不承诺零风险。按风险保留高价值不变量测试，探索夹具清理。发布与研发解耦，统一 release-plan / release 门禁，见 [发布规范](releases/README.md)。在线升级保留签名身份、任务排空、六小时后台检查和主动检查；新执行端的租约和迁移兼容性需纳入升级门禁，见 [在线升级](online-upgrade.md)。

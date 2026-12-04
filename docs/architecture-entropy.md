# 架构降熵与不变量验收账本

基线：`b2a7fa8`（v1.2.16 已发布后的归档）；本轮候选代码 `7d94010`。本账本记录证据而非功能需求正文，不能代替产品 memo。

## 量化与边界

- 按 Git 树中 Go、JS、MJS、Python、CSS、HTML 的物理行计数，生产代码 72,296 → 72,188（净减 108），测试/smoke 22,453 → 22,751（净增 298）。不含文档、生成制品、依赖；测试按 _test.go、.test.、smoke 路径识别。
- M3 Pro 同机三轮，200,000 个 16B 帧、尾读预算 1KiB：中位延迟 65.053ms → 1.352ms（48.1×），每操作堆分配 17,963,713 → 5,480 B（-99.97%）。512 个 4KiB 帧同预算：180.408 → 186.374us（+3.3%），20,840 → 4,520 B（-78.3%）。常规顺序读保留旧实现；这不是全系统 RSS/吞吐结论。
- 三个二进制统一源码版本；删除两个重复平台 PTY 文件；文件锁归一但保留返回错误与权限检查。没有改变 SQL schema、持久化帧格式、五原语公共契约；生产运行不切换。
- 100× 全系统性能、90% 常驻资源下降、80% 生产行削减均未达成。每项必须定义工作负载、量测、行为等价边界后才可判定，不以缩减测试或去掉能力换数字。

## 不变量及当前证据

| 规则 | 自动证据/边界 |
|---|---|
| 公共五原语 JSON Schema 固定，动态能力与宿主状态独立 | TestPrimitiveSchemaGolden、TestProtocolDiagnosticEvidence；禁止自动更新 Golden 来掩盖漂移 |
| 字节无损、stdout/stderr 分离、游标按帧边界，半写帧不可推进 | TestFramedLosslessBinaryAndSeparatedStreams、TestFramedTailLegacyEquivalence（71序列×4种末尾×6预算×3过滤）、TestConcurrentFramedIOLogStress、TestFramedTailManyEmptyFrames |
| 单一终端拥有者；默认窗口尺寸与 resize 不漂移 | TestFileLockExclusionAndRelease、TestPTYOpenDefaultsAndResize；各平台真实系统仍需分别验证 |
| 请求幂等绑定意图，回执丢失不能触发重复执行 | TestRequestIdempotencyAndDuplicateSuppression、TestProductionExecutionLostReply |
| 权限不由别的能力隐式授予，撤销不能展示旧在线快照 | TestPolicyAndThreePillarGrants、TestRevokeNotificationAfterOnlineRemoval、TestAgentsWatchZeroMsWakeup |
| 执行终态与副作用分类独立，超时语义保持跨端 | TestExecutionEffectOrthogonalToLifecycle、TestResolveExecTimeoutContract |
| 消息确认与业务回复独立，分页不漏不重 | TestOwnerInboxAcknowledgeAwaitingReplyAndSurvival、TestOwnerInboxStablePagination |
| memo 限额原子化，授权范围变化不可复用旧请求绕过 | TestMemoConcurrentQuotaAndReopen、TestMemoReplayAfterOwnerRescopeDenied |
| 安装失败不能执行未验证的部分脚本；不得动其他服务 | TestShortJoinCommandsPinAndFailClosed、现有受控端 smoke；自启动正向真机仍有边界 |
| 宿主配置漂移/恢复必须保留身份 | TestClaudeProfileDiscovery、TestClaudeMultiProfileRewireAndRestore |
| 网关、中继、端点版本同源；发布绑定精确主干 CI | 三个本地实际二进制版本检查、scripts/release.test.mjs 的隔离 Git 门禁 |

这些是已识别的部分不变量，不是全系统形式化证明。公共规则及信任边界不可为了减行而删。待证明的候选：历史日志是否保证只追加及替换检测、跨端进程启动与环境解析是否等价、执行锁与 IO 生命周期是否同一事务语义、所有错误和终态映射是否为封闭状态空间。证明前不合并这些有语义差异的实现。

## 未来三年风险假设（不是事件预测）

| 风险类别 | 应覆盖的可重放反例/门禁 |
|---|---|
| 高密度日志、慢消费者、长历史 | 多种帧密度、截断及异常头，持续写入期间多游标读取，测 P95/P99、堆分配及磁盘字节；尾部索引只有证明只追加、身份和失效边界后才允许缓存 |
| 网络分区、重连、时钟跳跃 | 重复/乱序回执、断线中撤销、过期凭据、代理切换、跨节点恢复，不能重复执行或暴露旧授权 |
| 存储压力和进程崩溃 | 磁盘满、短写、数据库锁、进程强杀、重启后恢复；旧数据库只读兼容及一致性检查，不要求迁移 |
| 操作系统及宿主演进 | macOS/Windows/Linux 新版本权限、Shell/编码、证书后端、CLI 配置目录、MCP 缓存变更；真实制品与兼容矩阵 |
| UI 规模与长驻 | 大量任务/设备/消息，历史阅读不被新事件打断，窗口切换恢复、移动端断网；真实浏览器和长周期 RSS/CPU |
| 发布与升级链 | 签名失败、下载中断、运行时升级回滚、配置保留、旧宿主重新接入；禁止未验签执行或强制覆盖 |
| 并发状态竞争 | 幂等键、启动/取消/卸载竞态、备忘配额、消息分页边界、失效授权，race、模型化状态序列和故障注入 |
| 依赖与工具链变化 | 标准库/Go/Node/Python 新版本、跨架构、签名及 CI runner 排队；固定基线后按兼容性做升级试验 |

## 历史修复清单

只统计基线主干中提交标题以“修复:”开头的 63 个提交。其他标题、未提交的历史问题及一个提交里的多个缺陷尚需人工追溯。51 个提交同次改动过测试文件，其中 7 个提交涉及已消失的测试路径，不能据文件名直接认定有效覆盖；12 个没有同提交测试文件改动，本轮为其中 3 个补直接回归，剩余 9 个待溯源（部分为文档/基础设施）。现存文件证据也需要核对断言能否杀死原缺陷。不得直接恢复旧架构或把所有旧测试不加区分重新堆入仓库。

| 提交 | 修复 | 同提交测试路径 / 本轮直接补证据 | 证据状态 |
|---|---|---|---|
| `372dcae` | 修复: Claude 接入——覆盖第三方与独立配置并支持重新接入 | `internal/gateway/claude_wiring_test.go` | 有同提交证据，待核对断言 |
| `a3e8e18` | 修复: 受控端生命周期——自启动归属保护与真实制品验收 | `internal/endpoint/autostart_test.go`<br>`scripts/smoke.mjs` | 有同提交证据，待核对断言 |
| `7dccde6` | 修复: 短码信任链——固定公钥校验与完整下载后执行 | `internal/gateway/short_join_trust_test.go` | 有同提交证据，待核对断言 |
| `dcfc316` | 修复: 执行契约——统一超时策略与脚本端终态 | `internal/endpoint/runner_timeout_test.go`<br>`internal/gateway/poly_stream_test.go`<br>`internal/ptycore/timeout_test.go` | 有同提交证据，待核对断言 |
| `d29d846` | 修复: 消息完整性——主人收件稳定游标与统一字数 | `internal/engine/collab_owner_test.go` | 有同提交证据，待核对断言 |
| `f7b3bcd` | 修复: 备忘一致性——原子容量与提交配额 | `internal/engine/memo_test.go` | 有同提交证据，待核对断言 |
| `dfb4443` | 修复: 受控端卸载边界——保护主控数据与可信制品下载 | `internal/endpoint/agent_uninstall_test.go`<br>`internal/gateway/poly_windows_test.go` | 有同提交证据，待核对断言 |
| `e967aae` | 修复: macOS 验收——隔离 Vision 诊断与二维码有效载荷 | `internal/gateway/qrcode_test.go` | 有同提交证据，待核对断言 |
| `ac23408` | 修复: 跨平台权限测试——隔离 macOS 专属探针用例 | `internal/tcc/tcc_darwin_test.go`<br>`internal/tcc/tcc_test.go` | 有同提交证据，待核对断言 |
| `f3d08c7` | 修复: 广播能力发现——区分全员发送与指定接收者 | `internal/gateway/catalog_test.go` | 有同提交证据，待核对断言 |
| `add4d16` | 修复: macOS 升级切换——重新登记服务与跨重启诊断 | `cmd/magterm/service_darwin_test.go`<br>`internal/gateway/update_test.go`<br>`internal/update/attempt_test.go` | 有同提交证据，待核对断言 |
| `95e690c` | 修复: AX 远端续读——保留节点路由与状态新鲜度 | `internal/engine/node_observations_test.go`<br>`internal/gateway/ax_disclosure_test.go` | 有同提交证据，待核对断言 |
| `51fbe32` | 修复: AX 集成收口——统一确认契约和远程任务筛选 | `internal/gateway/ax_disclosure_test.go`<br>`internal/gateway/collab_onboarding_lifecycle_test.go`<br>`scripts/smoke.mjs` | 有同提交证据，待核对断言 |
| `b8f57ca` | 修复: 协作信箱——主人消息豁免隐式确认、统一待确认投影与广播按会话扇出 | `internal/engine/ax_observation_test.go` | 有同提交证据，待核对断言 |
| `d4aac42` | 修复: 引擎观测——前置鉴权与轨迹查询全程受上下文约束并失败闭合 | `internal/engine/ax_observation_test.go` | 有同提交证据，待核对断言 |
| `dc4fb3d` | 修复: 工牌活跃时间——区分实际执行与最近调用 | `scripts/web-api.test.mjs` | 有同提交证据，待核对断言 |
| `67b8b5b` | 修复: MCP 子进程清理——限制继承管道导致的发现超时 | `internal/gateway/catalog_test.go` | 有同提交证据，待核对断言 |
| `eec75be` | 修复: 会话生命周期 v3——硬化交班原子锁、全类型活跃任务守卫与终态校验 | `internal/gateway/collab_onboarding_lifecycle_test.go` | 有同提交证据，待核对断言 |
| `ddedf0f` | 修复: 会话生命周期 v3——收敛活跃任务交班守卫、跨节点雷达隔离与重启因果序号恢复 | `internal/gateway/collab_onboarding_lifecycle_test.go` | 有同提交证据，待核对断言 |
| `5b78c08` | 修复: 会话工牌——分离空闲、待收消息与真实唤醒状态 | `internal/gateway/http_test.go`<br>`internal/gateway/mobile_remote_test.go`<br>`scripts/web-api.test.mjs` | 有同提交证据，待核对断言 |
| `13a458d` | 修复: 协同通信——强化监听优先投递与会话恢复 | `internal/gateway/collab_reliability_test.go` | 有同提交证据，待核对断言 |
| `5619888` | 修复: 手机通知——新增自有中继直连秒推通道并修复苹果 APNs VAPID 域名校验 | `internal/gateway/mobile_remote_test.go` | 有同提交证据，待核对断言 |
| `67be4e5` | 修复: 跨跳测试——等待远端首次输出到达消除云端双核竞态 | `internal/gateway/execution_delegate_test.go` | 有同提交证据，待核对断言 |
| `6268a4c` | 修复: 执行记录——实时调用不打断历史阅读 | `scripts/routing-smoke.mjs` | 有同提交证据，待核对断言 |
| `33c2109` | 修复: Python节点发现——移除阻塞式主机名DNS反查避免握手超时 | TestPythonLocalAddressDiscoveryDoesNotResolveHostname | 本轮直接回归通过 |
| `ac78717` | 修复: 无头宿主与防火墙兼容——避免非控制台会话死锁并适配防火墙回退测试 | `internal/gateway/human_gate_test.go`<br>`internal/gateway/mutual_cross_regression_test.go`<br>`internal/gateway/relay_mesh_test.go`<br>`internal/relay/multipath_test.go` | 有同提交证据，待核对断言 |
| `ea59d68` | 修复: 桌面共驾与人工介入——闭环十项交叉审计反例缺陷 | `internal/gateway/gemini_cross_audit_regression_test.go` | 有同提交证据，待核对断言 |
| `8db237b` | 修复: 连接执行管道——闭环任务归属、离线配对与端口预览审计缺陷 | `internal/gateway/exec_receipt_test.go`<br>`internal/gateway/execution_delegate_test.go`<br>`internal/gateway/nearby_test.go`<br>`internal/gateway/port_forward_test.go`<br>`internal/gateway/relay_mesh_test.go`<br>`internal/gateway/topology_embedded_test.go`<br>`internal/relay/multipath_memory_test.go` | 有同提交证据，待核对断言 |
| `304aa7d` | 修复: 执行回执——绑定启动意图并保留已创建任务句柄 | `internal/engine/ssh_test.go`<br>`internal/gateway/exec_receipt_test.go`<br>`internal/gateway/relay_mesh_test.go` | 有同提交证据，待核对断言 |
| `a0608f0` | 修复: 执行计划——恢复仍在进行中的 P1-GPT-1 局域网首次配对收口项 | — | 待溯源 |
| `ee90d08` | 修复: 预览与执行管道——隔离 Cookie、设备身份与故障回归 | `internal/gateway/execution_production_fault_test.go`<br>`internal/gateway/port_forward_test.go`<br>`internal/gateway/topology_embedded_test.go` | 有同提交证据，待核对断言 |
| `04f8d4b` | 修复: OAuth 授权码——跨重启原子单次消费 | `internal/gateway/mcp_oauth_replay_test.go` | 有同提交证据，待核对断言 |
| `6d7e5dd` | 修复: 中继注册——成功 ACK 前发布在线节点 | `internal/relay/compat_watch_test.go` | 有同提交证据，待核对断言 |
| `9d7e332` | 修复: 盲中继并发撤销——先摘除在线表项再广播版本唤醒消除竞态 | TestRevokeNotificationAfterOnlineRemoval | 本轮直接回归通过 |
| `f62877e` | 修复: 官网——恢复原设计与交互，仅更新内容 | — | 待溯源 |
| `76291aa` | 修复: 连接安全——身份隔离与离线撤销闭环 | `internal/engine/assistance_test.go`（路径已消失）<br>`internal/engine/node_binding_test.go`（路径已消失）<br>`internal/gateway/relay_device_test.go`（路径已消失） | 需核对迁移/替代断言 |
| `3c40b4c` | 修复: 工具链——更新至 Go 1.27.4 | — | 待溯源 |
| `3ba1a29` | 修复: 公网中继——独立网关展示与连接状态闭环 | `internal/gateway/topology_snapshot_test.go`（路径已消失）<br>`scripts/smoke.mjs` | 需核对迁移/替代断言 |
| `7998d38` | 修复: 公网中继部署——本机制品优先与 SSH 传输 | `internal/gateway/relay_deploy_test.go`（路径已消失） | 需核对迁移/替代断言 |
| `59cb517` | 修复: 公网中继部署——真实能力检查与逐步回执 | `internal/gateway/relay_deploy_test.go`（路径已消失）<br>`scripts/smoke.mjs` | 需核对迁移/替代断言 |
| `d391f98` | 修复: 调度器——容忍状态读取延迟与接续发布任务 | `scripts/runner-routing.test.mjs` | 有同提交证据，待核对断言 |
| `8aabbf9` | 修复: 发版收口——邀请状态与旧窗口隔离 | `internal/gateway/wizard_invite_test.go`（路径已消失）<br>`scripts/smoke.mjs` | 需核对迁移/替代断言 |
| `d4b556f` | 修复: 发布签名——兼容旧 PKCS12 证书容器 | — | 待溯源 |
| `70be610` | 修复: 设备网络——登记身份与跨网任务隔离，恢复实时路由入口 | `internal/gateway/delegated_tools_test.go`（路径已消失）<br>`internal/gateway/gateway_children_test.go`（路径已消失）<br>`internal/gateway/relay_device_test.go`（路径已消失）<br>`scripts/routing-smoke.mjs` | 需核对迁移/替代断言 |
| `f272b6a` | 修复: 远端与本机 sudo——绕过 macOS path_helper 覆盖并修正 askpass 转义 | — | 待溯源 |
| `ced5935` | 修复: 权限单测——适配无密 CI runner 并验证密钥库与垫片隔离 | `internal/engine/sudo_test.go` | 有同提交证据，待核对断言 |
| `9f5309d` | 修复: 管理员权限——打通密码验证钥匙串托管、透明提权与弹窗居中 | — | 待溯源 |
| `073c7cf` | 修复: 终端权限——区分身份验证、系统拒绝及 SSH 故障 | `internal/engine/sudo_test.go` | 有同提交证据，待核对断言 |
| `d3dd899` | 修复: 信号验收——等待登录 Shell 就绪后验证 SIGINT | `internal/engine/engine_test.go` | 有同提交证据，待核对断言 |
| `ebcac30` | 修复: 浏览器验收——隔离启动检查和手动更新请求计数 | `scripts/routing-smoke.mjs` | 有同提交证据，待核对断言 |
| `a96e1c0` | 修复: 终端权限——以原生 WebView 兼容弹窗呈现 sudo 验证 | `scripts/routing-smoke.mjs` | 有同提交证据，待核对断言 |
| `99ae940` | 修复: 社区签名——临时钥匙串加入运行器搜索列表 | — | 待溯源 |
| `1e1b9fd` | 修复: macOS 打包——兼容空签名参数与系统 Bash | — | 待溯源 |
| `7050f17` | 修复: CI 工具链——兼容未预装 Go 的运行器 | — | 待溯源 |
| `8043adb` | 修复: macOS 遥测——按数值解析 CPU 空闲比例 | TestDarwinCPUProbeNumericIdle | 本轮直接回归通过 |
| `6b4b7a2` | 修复: 产品运行生命周期——显式解除接入与真实区间遥测 | `cmd/magterm/service_darwin_test.go`<br>`internal/engine/telemetry_test.go` | 有同提交证据，待核对断言 |
| `dd7f80c` | 修复: 服务卸载——禁止未安装网关被 MCP 自愈重新拉起 | `cmd/magterm/service_darwin_test.go` | 有同提交证据，待核对断言 |
| `b9da9b8` | 修复: 控制台 API——明确调用契约并防止误报守护进程异常 | `scripts/web-api.test.mjs` | 有同提交证据，待核对断言 |
| `d459d37` | 修复: 更新发现——显式检查入口与控制台打开检查 | `internal/gateway/update_test.go`<br>`scripts/routing-smoke.mjs` | 有同提交证据，待核对断言 |
| `4cdf5c3` | 修复: 在线升级界面——正确提交请求并识别快速版本切换 | `scripts/routing-smoke.mjs` | 有同提交证据，待核对断言 |
| `5ed5171` | 修复: 升级防停机——MCP 断联自愈、launchctl 重试与看门狗回滚 | `cmd/magterm/service_darwin_test.go`<br>`internal/gateway/resource_discovery_test.go`（路径已消失）<br>`internal/gateway/update_test.go` | 需核对迁移/替代断言 |
| `8ccb2fa` | 修复: 客户端接入——识别程序升级后的旧宿主并修正重启等待 | `internal/gateway/agent_restart_wiring_test.go` | 有同提交证据，待核对断言 |
| `2df1c84` | 修复: 工程门禁——确保前端语法失败阻断检查并验证暂存边界 | `scripts/check-pre-commit.test.mjs` | 有同提交证据，待核对断言 |

## 2026-12-04：能力直达与正向分层

本阶段由产品负责人重新排序：先完成内部结构归一和执行最短路径，不为尚未定型的历史内部接口增加兼容分支；公共五原语、真实授权、执行语义和数据所有权仍然是架构边界。历史测试只维护有现实价值的行为约束。

### 单向依赖与能力可见性

| 层 | 职责 | 事实源 |
|---|---|---|
| 公共入口 | exec / session / io / jobs / nodes | gateway 工具 schema |
| 发现 | 48 个静态操作入口、动态 MCP 工具及 Skill 资源；搜索结果附最短调用模板 | operations.go、动态授权资源目录 |
| 领域调度 | 执行、会话、节点、协作、备忘、人工交互等业务语义 | 领域 handler |
| 执行内核 | 进程、PTY、流、信号、句柄、任务生命周期 | engine / ptycore |
| 适配 | OS、SSH、中继、MCP 与外部能力 | 对应适配器 |

48 个入口是操作索引，不是新增 48 个 MCP 工具或底层机制。知道名字直接调用；未知名字搜索；只在参数未知时查看 schema。动态工具只在需要时发现，不把全量 schema 塞进上下文。静态精确名称通过一次 map 查找，纯查询不创建任务、登记工牌或领取消息；显式会话控制仍进入正常调度。权限检查与执行事实保留，不通过缓存绕过。

### 量化结果

Apple M3 Pro，隔离数据库 80 条技能，同一基准函数、三轮中位数。单位 ms：

| 路径 | 优化前 | 优化后 |
|---|---:|---:|
| 内部精确搜索 | 1.347 | 0.0186 |
| 内部精确详情 | 0.609 | 0.0132 |
| 内部帮助分类 | 1.375 | 0.0758 |
| 内部广泛搜索 | 1.429 | 0.6504 |

完整本地网关分发路径（含鉴权和调用解析）的优化后中位数：精确 0.0528 ms、模糊帮助 0.6863 ms、广泛 0.6707 ms。以上为本地基准，不包含模型推理、宿主网络或首次冷启动远端服务。目标是继续压缩真正的热点及 P95/P99，不宣称全系统已加速 100 倍。

提交 61eb6be：能力目录操作直达、轻量资源投影与纯查询分流。定点 Catalog/AX/Protocol/HumanGate/C08/Golden 及隔离 make check 通过；未升级生产。后续仍需以实际调用热点继续归一领域调度与执行内核。

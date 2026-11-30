# Magterm 研发路线与验收

状态：当前处于架构共识与基线收口期。架构总纲见 [design.md](design.md)，内部协议见 [execution-contract.md](execution-contract.md)，中继见 [relay-architecture.md](relay-architecture.md)。Phase 是交付依赖，不是版本号或排期；没有批准不开始架构业务实现，不打 Tag。

## 当前基线与证据

最近正式发布 v0.8.9；v1.0.0 是旧产品体系的收口候选，暂不纳入 Fabric/Relay 新纪元实现。用户已授权收口此前工作区全部代码；现有 Terminal Card、遥测、BusyBox 和直接 sudo 开关已审查并独立提交。旧方案的自动管理员密码存储/注入不进入正式候选；改用 OS 已有非交互授权验证。基线候选 SHA 由发布准备提交绑定，实际发布以 CI 与 Release 为准。

| 已有主干能力 | 状态与边界 |
| --- | --- |
| 五原语 Protocol 1.0 | 双审批目录锁、桥接指纹、真实 listChanged；宿主缓存由宿主决定 |
| Local / Native SSH / Reliable SSH | 原生 Shell/PTY、ControlMaster、让出与续读、任务持久化；目标契约尚未统一 |
| 可逆接入 | 三方逻辑配置、冲突保护、撤销及兜底；实际宿主回归仍需验证 |
| 资源库 | 用户主动发现、MCP/Skills/Programs、来源身份、默认关闭、显式授权；复杂格式不静默转换 |
| MCP Runtime | stdio/HTTP/SSH、RPC 长任务/取消/幂等/结构化结果、OAuth public client；动态注册/client secret/非标准鉴权未覆盖 |
| 资源运行态与版本 | CUA 与 MCP 统一租约、运行诊断、Skills 5 份快照、MCP 5 份结构历史、安全回退、来源更新，主干已实现而未随 v0.8.9 全量发布 |
| 发版与升级 | 统一发布入口、中文说明、候选绑定、CI 门禁、完整草稿校验、跨版本历史；新发布流程尚未真实正式发版，Apple Developer ID 公证待配置 |

v1 收口验收：本次候选 make verify（全量静态/Go/Node、CLI/MCP smoke、浏览器）通过，执行/资源/升级定点 race 和真实 CUA 只读调用通过。真实 SQLite 在线备份与恢复副本完整性/外键检查通过；隔离候选连接原有五台实际机器，Local/SSH 的命令、stdout/stderr 和遥测均通过（macOS CPU 数值解析随后修复，本机 top 独立实测通过）。历史真实 ChatGPT 图片与远端 PTY、已安装双宿主桥接 Skill/PNG/CUA 验证仍有证据；Gemini 模型侧当前断开，未宣称通过；ChatGPT 宿主缓存刷新与跨应用桌面操作闭环仍需实际宿主验收。

## P0 · 基线收口（动刀前）

- 对现有工作区逐模块复核，独立提交由实际贡献者完成，不打 Tag；确认无其他未审阅修改。
- 运行 make check、go test ./...、高风险定点 race、CLI/MCP smoke、浏览器回归；核对公开工具目录锁、权限开关、按需遥测、BusyBox 及已有 OAuth/资源版本。
- 逐台记录真实节点身份、OS/架构、模式、能力、可达性及通过项，五台是目标清单而不是预先通过的数量。
- 记录 clean SHA、DB 备份/恢复验证及当前性能对照。评审 Execution Contract v1 与 Relay RFC，冻结约束而非提前冻结所有实现参数。

## Phase 1–6 · Unified Execution Fabric

| 阶段 | 范围 | 退出门禁 |
| --- | --- | --- |
| P1 统一执行契约 | 薄 Backend 接口与 Local/SSH 适配；复用现有 worker、PTY、ControlMaster、Reliable SSH、gateway proxy 兼容；先不改 schema | K1/K8/K9、现有权限与幂等回归，公开工具目录不变；真实节点对照 |
| P2 节点与连接解耦 | 稳定 NodeID、名称映射、连接代次、统一 Registry；临时内存登记与租约；持久历史独立 | K2/K3/K6/K7，SQLite 副本迁移、重复执行、崩溃与回退；旧 wildcard 不扩张 |
| P3 Endpoint | Controller 内嵌与独立 Endpoint（Unix 单二进制 + Android 极薄原生壳设计）复用原生执行；接受证据、续读、能力声明、本地所有者约束 | K1/K3/K5–K10；本机/测试网络故障注入，未知结果不重放 |
| P4 Relay | 自建中继，可信分发、双向认证 E2EE、出站连接、流控、重连、撤销 | K4/K5/K6/K7/K10；公网跨网、代理失败、篡改/重放、断网租约专项验证；未审计不得生产开放 |
| P5 统一资源网络 | MCP/Skills/Programs、按需遥测、资源诊断、权限、任务历史经统一路由；不另造业务模型 | 资源与执行归属一致、跨节点隔离、类型化数据完整；真实宿主调用 |
| P6 产品与跨平台验收 | 一行可信接入、Terminal Card、明确授权/期限、结束协助；macOS/Linux/OpenWrt/容器及 Android（Termux / 极薄 Endpoint APK / ADB 桥接）逐项验收 | 全部 K1–K10、失联/过期/退出/清理、工业/移动原子能力固化闭环、端到端 UX 与安全审阅 |

实现顺序只在评审后启动；每阶段可独立回退、提交、验收。P1–P2 不为 Relay 预写第二套执行内核。先 Unix-like，Windows、额外协议、多 Relay 和大文件传输另行规划。细化签名、存储与测试矩阵以契约为唯一权威。

## 版本与产品化

- 正式发布版本只在发布准备时决定，日常提交不升版。现有 v0.8.x 维护与 Beta 收口不要求先发布全部 Fabric；任何 Release 必须明确已交付/实验/待验证的范围。
- v0.9.0 Beta 门禁：三视图完整、真实 ChatGPT/Gemini 操作（或明确支持边界）、资源/授权/多模态/跨节点闭环、不可变协议、候选发布门禁；是否纳入 Relay 由 P4–P6 验收决定，不把 RFC 当已发布。
- v1.0 产品化：现有架构候选已完成工作区收口、统一发版入口、资源版本、终端卡片、解除接入/服务卸载、签名公证流程与本地回归。正式发布仍需真实 Developer ID Application 及公证凭据，实际 GitHub CI/制品与宿主验收证据；没有签名凭据时拒绝打 Tag，不降级为 ad-hoc 正式包。新纪元 P1 等待基线锁定与评审，不混入 v1.0.0 候选。

日常定点测试，风险变化才扩大；长期保留 K1–K10、权限、幂等、配置恢复、输出字节及故障隔离。发版必须按 [发布规则](releases/README.md)，升级遵循 [在线升级](online-upgrade.md)。所有结论绑定候选和环境，未跑明确记录，不为测试虚构通过。

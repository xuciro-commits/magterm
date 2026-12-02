# Magterm 执行计划（Plan）

> **规则：做完一刀，删掉一刀。谁实现垂直链路，谁端到端负责该链路的单测、异常恢复与真实路径验收。**

## 双轨并行分工约定（按「垂直能力闭环」50 : 50 正交切分）

为避免“横切前后端导致互相等待接口、共享大文件冲突或底层责任悬空”，全计划按两条互不阻塞的**垂直业务闭环**并行推进，严禁顺手塞入 [roadmap.md](roadmap.md) 已明令排除的过度安全/合规包袱：

1. **独立工作树与提交规范**：
   - 两轨各自在独立工作树开发（`git worktree add ../magterm-gpt -b wave/gpt origin/main` 与 `git worktree add ../magterm-gemini -b wave/gemini origin/main`），仅暂存各自修改路径（`git add <paths>`）。
   - 每完成一个独立子项，必须跑通 `make check`、定点 `go test` 与真实调用路径验证，变基合入 `main` 后从本文件删去已完成项。
2. **两条垂直轨道与职责边界**：
   - **GPT 轨（连接与执行管道闭环）**：端到端负责「多路径直连抢跑与中继回退、执行副作用确定性标记（`effect`）与切路防重跑、局域网发现与公钥漫游、`/fwd/{port}/` 端口预览、管道故障注入回归与 OAuth 授权码落盘防重放」。
   - **Gemini 轨（桌面穿透与人机共驾闭环）**：端到端负责「`cua-driver` 全量解封与远端 Mac 透传（接入异步 `mcp_jobs` 与 `RequestID`）、落盘 `Pause / Stop` 急停与 5 秒键鼠礼让、`waiting_for_human` 跨重启可续接摇人状态机、手机端加密 Web Push、`Glass` 视觉接管 Sidecar 与 `magterm-setup` 内置技能」。
3. **两条正交基础约定（无交叉依赖，各自直接落地）**：
   - **生命周期与副作用确定性正交**：保留现有生命周期状态（`running / succeeded / failed / interrupted` 及新增 `waiting_for_human`）不变；错误与中断回执仅正交附带 `effect: "none" | "unknown"`（连接/启动前失败为 `none` 可安全重试；已发出但断连或超时未确认为 `unknown`，提示先查 `jobs` 或窗口状态）。
   - **`waiting_for_human` 恢复与并发语义**：挂起单持久化于 `mcp_jobs`（带 `expires_at` 过期时间，`RecoverMCPJobs` 启动时不将其误标为 `interrupted`）；人类应答采用单次 CAS 原子写入（桌面与手机同时点击仅首答生效，返回应答文本/确认结果供调用方通过既有 `jobs / io` 领取，不自动隐式重放高危动作）。

## 第一期：短期立即并行（Phase 1 / P0 —— 零前置依赖，双轨同时启动）

### GPT 轨（P0 连接抢跑与执行管道确定性）
- [ ] **P0-GPT-1 `Gateway ↔ Equipment` 150ms 直连抢跑 + 盲中继无感兜底**：新增 `internal/relay/multipath.go` 并联动 `internal/gateway/relay_mesh.go`、`poly_agent.py/.js`，端点在 `/v2/agent` 上报私钥签名的局域网 / Tailscale / VPN 候选地址；拨号层并行执行 150ms 直连 TCP 抢跑与 `/v2/bridge` 盲中继回退（全程复用同一套 Ed25519 公钥钉死 `TLS 1.3 E2EE`），并在节点诊断信息中如实暴露当前传输路径、RTT 与回退原因。
- [ ] **P0-GPT-2 执行管道副作用确定性标记（`effect`）与切路防重跑**：在 `internal/engine/execution.go`、`ssh_exec.go` 与 `internal/gateway/topology_routes.go` 为失败/中断路径精确标注 `effect: "none" | "unknown"`，对齐 `RequestID` 幂等保护，确保多路径切换、SSH 闪断或网关转发中断时绝不自动重复启动已投递命令，并补齐断连/重放确定性测试。

### Gemini 轨（P0 全量桌面穿透与急停礼让闭环）
- [ ] **P0-Gemini-1 全量打通 `cua-driver`、跨节点透传与异步任务化**：重构 `internal/gateway/capabilities.go`，移除 9 操作死白名单、18s 硬超时与仅限 `local` 限制，兼容 `RequestID` 与长耗时 `mcp_jobs` 异步续读，打通本机及远端 Mac 节点的 `run_steps(observe)` 差分批处理、`agent_display` 虚拟屏幕（含会话结束自动回收）、`verify_state` 与录制；保留密码框防明文读写保护。
- [ ] **P0-Gemini-2 落盘级 `Pause / Stop` 急停闸门、5 秒键鼠礼让与防自批锁**：新增 `internal/gateway/human_gate.go` 并联动 `desktop.go`、`cmd/magterm/desktop_darwin.go` 与 `internal/gateway/web/*`，原子落盘 `agent-status.json`（重启仍保持 `Stopped` 锁死，急停时即时阻断排队与批处理后续子步），实现物理屏幕人类键鼠活动 5 秒自动礼让（虚拟屏除外）与本机 Agent 动作后 10 秒防屏幕自批锁。

## 第二期：中期并行推进（Phase 2 / P1 —— 局域网发现预览 × 异步摇人推送）

### GPT 轨（P1 局域网零配置发现与远程端口预览）
- [ ] **P1-GPT-1 可开关同局域网设备发现与公钥指纹漫游记忆**：新增 `internal/gateway/nearby.go` 并联动 `internal/engine/nodes.go`、`store.go`，支持同网段设备自动发现（发现不等于放行，首次连接确认后签发滑动通行证），并在 DHCP 换 IP 或切入 VPN 时凭设备公钥指纹自动重连已记忆节点。
- [ ] **P1-GPT-2 白名单制 `/fwd/{port}/` 远程开发端口秒级预览**：新增 `internal/gateway/port_forward.go`，仅对主人显式放行的目标端口提供免公网暴露的 HTTP 与 WebSocket 反向代理预览（使用基于令牌派生的安全 HMAC Cookie 鉴权）。

### Gemini 轨（P1 可续接人类介入状态机与手机锁屏通知）
- [ ] **P1-Gemini-1 `jobs / io` 内建跨重启 `waiting_for_human` 摇人状态机**：升级 `internal/engine/mcp_jobs.go` 与 `internal/gateway/mcp_job_views.go`，支持 Agent 遇扫码、2FA 验证码或高危确认时转入 `waiting_for_human`（同问题自动去重、单客户端上限 3 单、跨守护进程重启保留至过期、CAS 单次原子应答），并在桌面与 Web 控制台弹出原生应答卡片。
- [ ] **P1-Gemini-2 宿主直发 RFC 8291 端到端加密手机 Web Push**：新增 `internal/gateway/web_push.go` 与 PWA Service Worker 订阅流，免第三方云账号直接由宿主 VAPID 密钥向主人手机锁屏推送加密通知，支持在外一键批复 `waiting_for_human` 或回传验证码。

## 第三期：长期深化演进（Phase 3 / P2 —— 故障回归底座 × 视觉接管与自动布防）

### GPT 轨（P2 管道故障注入底座与凭据防重放补丁）
- [ ] **P2-GPT-1 内存假节点与网络/执行确定性故障注入底座**：新增 `internal/engine/testmode.go`，提供不触碰真机的假终端节点与丢包、半开断连、中继切直连、`effect: unknown` 注入钩子及端到端回归测试集。
- [ ] **P2-GPT-2 OAuth 授权码落盘单次消费防重启重放**：在 `internal/engine/mcp_oauth.go` 与 `internal/gateway/mcp_oauth_provider.go` 将短期授权码消费记录落入 SQLite（保持现有无状态签名令牌轻量化架构不变，仅堵住守护进程重启窗口内的授权码重放）。

### Gemini 轨（P2 `Glass` 视觉接管 Sidecar 与一键布防技能）
- [ ] **P2-Gemini-1 能力墙收编 `Glass` 可选外部视觉接管 Sidecar**：新增 `internal/gateway/sidecar_glass.go`，零内核耦合检测目标主机已安装的 `glass`，在人类需要视觉接管时按需签发单次限时受限的浏览器画面链接并与退出回收联动。
- [ ] **P2-Gemini-2 内置 `magterm-setup` 跨机自动布防技能**：在 `internal/engine/skills/` 内置标准安装与体检技能，支持本地 AI 通过 SSH 自动完成远端机器安装、自检、入网绑定并精准提示必要的系统权限开关。

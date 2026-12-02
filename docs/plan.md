# Magterm 执行计划（Plan）

> **规则：做完一刀，删掉一刀。**

## 双轨并行开发约定（Gemini × GPT 同时推进）

1. **独立工作树与无冲突合入**：
   - 两轨分别在独立工作树并行开发（例如 `git worktree add ../magterm-gemini -b wave/gemini main` 与 `git worktree add ../magterm-gpt -b wave/gpt main`），严禁互相覆盖未提交改动。
   - 严格按各自负责路径分段暂存（`git add <paths>`），每完成一个可独立编译与验收的子项，跑通 `make check` 与对应定点 `go test` 后变基合入 `main`，并从本文件删除该已完成项。
2. **优势分工与归属路径边界（50% : 50% 对等配平）**：
   - **GPT 轨（内核状态机不变量、分档授权/密码学契约、OAuth 轮换预算与故障注入测试底座）**：主责 `internal/engine/{execution_outcome,execution,client_lifecycle,store,mcp_jobs,mcp_oauth,budget,action_sig,audit_chain,testmode}*.go` 与 `internal/gateway/mcp_oauth*.go`。
   - **Gemini 轨（跨网多路径拓扑、原生驱动/Sidecar 跨机透传、桌面/Web/手机人机交互闭环与真机联调）**：主责 `internal/relay/*`、`internal/gateway/{capabilities,human_gate,desktop,relay_mesh,topology_routes,nearby,nodes,sidecar_glass,web_push,port_forward,poly_*}*.go`、`internal/gateway/web/*` 与 `skills/*`。
3. **P0 先行冻结的咬合契约（Seam Contracts）**：
   - **三态结果枚举 `OutcomeState`**：统一使用 `completed`、`not_started`（未发生副作用，可安全重试）、`unconfirmed`（已发出但未获确认，须先查 `jobs` 或窗口状态再决策）。
   - **实时权限与预算复核**：统一通过 `Store.CheckLive(p Principal, scope CapabilityScope, units int) (Principal, error)` 在队列出队、`jobs / io` 续读及输入落地前重验吊销状态、能力档位与剩余预算。
   - **人类介入挂起状态**：复用 `mcp_jobs` 体系，新增 `waiting_for_human` 状态；超过单次同步等待窗口（15s–20s）未获批复时返回 `state="waiting_for_human"` 与 `job` 标识，客户端通过既有 `jobs / io` 原语续读结果，不新增顶层 MCP 工具。

## 第一期：短期立即并行（Phase 1 / P0 —— 可靠执行底座 × 全量人机共驾）

### GPT 轨（P0 内核与授权状态机）
- [ ] **P0-GPT-1 三态执行不确定性建模与幂等对齐**：新增 `internal/engine/execution_outcome.go` 并接入 `execution.go`，将进程启动前拒绝、传输中断、超时转后台等路径精确映射为 `completed / not_started / unconfirmed`，补齐结构化提示与不变量单测。
- [ ] **P0-GPT-2 `ClientGrants` 四档权限与全周期 `CheckLive`**：在 `client_lifecycle.go` 与 `store.go` 落地 `view-only / gui-bounded / workspace-exec / full-owner` 四档模型（`gui-bounded` 显式禁止裸 Shell 与 PTY），在排队唤醒及 `jobs / io` 读写边界强制执行实时吊销与作用域复核。
- [ ] **P0-GPT-3 `jobs / io` 持久化 `waiting_for_human` 状态机**：在 `mcp_jobs.go` 实现人类协助/确认挂起单（同发起者同问题自动去重、单客户端最多 3 个未决挂起、应答严格绑定发起者 Principal 防串读、完成后保留 1 小时供续读领取）。

### Gemini 轨（P0 跨节点桌面穿透与急停交互闭环）
- [ ] **P0-Gemini-1 解封 `cua-driver` 全量原语与跨节点透传**：重构 `internal/gateway/capabilities.go`，移除 9 操作死白名单与仅限 `local` 节点限制，放通本机及远端 Mac 节点的 `run_steps(observe)` 差分批处理、`agent_display` 虚拟屏幕、`verify_state` 与轨迹录制；在 `gui-bounded` 档落地禁区应用拦截（钥匙串、密码本、系统设置、终端及网关自身）与物理屏 5 秒键鼠礼让（`HUMAN_QUIET`）。
- [ ] **P0-Gemini-2 落盘级 `Pause / Stop` 急停闸门、防自批锁与协助卡片**：新增 `internal/gateway/human_gate.go` 并联动 `desktop.go` 与 `web/`，原子落盘 `agent-status.json`（进程重启仍保持 `Stopped` 锁死），实现本机 Agent 动作后 10 秒内禁止屏幕自批授权（`AGENT_AT` 锁），并在 macOS 菜单栏与控制台补齐一键暂停/急停及 `waiting_for_human` 原生应答卡片。

## 第二期：中期并行推进（Phase 2 / P1 —— 多路径直连抢跑 × 凭据预算防护）

### GPT 轨（P1 凭据防盗用与配额防失控）
- [ ] **P1-GPT-1 OAuth 2.1 Refresh Token 轮换盗用熔断与数字配对授权**：升级 `internal/gateway/mcp_oauth_provider.go` 与 `internal/engine/mcp_oauth.go`，落地带 30 秒网络重试宽限期的刷新令牌单次轮换（宽限期外旧令牌二次重放立即吊销整个客户端授权），并为异地 OAuth 同意页增加 4 选 1 数字配对校验。
- [ ] **P1-GPT-2 加权操作预算与超限挂起恢复**：新增 `internal/engine/budget.go`，按真实动作步数计量受限客户端每小时预算（如 `run_steps` 按内部实际执行步数扣减），超限自动转入暂停等待主人一键恢复并重置窗口。

### Gemini 轨（P1 混合网络抢跑与局域网自发现）
- [ ] **P1-Gemini-1 `Gateway ↔ Equipment` 150ms 直连抢跑 + 盲中继无感兜底**：新增 `internal/relay/multipath.go` 并接入 `relay_mesh.go` 与 `poly_agent.py/.js`，端点在 `/v2/agent` 上报经私钥签名的局域网 / Tailscale / VPN 候选地址，拨号层执行 150ms 直连 TCP 抢跑与 `/v2/bridge` 盲中继回退，全程复用同一套 Ed25519 公钥钉死 `TLS 1.3 E2EE` 契约。
- [ ] **P1-Gemini-2 可开关同局域网零配置发现与公钥漫游记忆**：新增 `internal/gateway/nearby.go` 并联动 `nodes.go`，支持同网段设备自动发现（发现不等于放行，首次连接确认后签发滑动设备通行证），并在 DHCP 换 IP 或切入 VPN 时凭设备公钥指纹验明真身自动重连。

## 第三期：长期深化演进（Phase 3 / P2 —— 零信任指令验签 × 视觉接管与故障底座）

### GPT 轨（P2 密码学指令绑定与确定性回归底座）
- [ ] **P2-GPT-1 Passkey 具体动作载荷签名与 `nonces.json` 故障默认拒绝**：新增 `internal/engine/action_sig.go`，支持高危操作审批绑定 `{node_id, request_id, action_digest, exp, nonce}` 的 WebAuthn P-256 验签；防重放记录损坏且未满最大命令有效期时强制 Fail-Closed 拒绝执行。
- [ ] **P2-GPT-2 防篡改审计链锚点与 `--test` 确定性故障注入底座**：新增 `internal/engine/audit_chain.go` 与 `testmode.go`，构建不触碰真实屏幕/真机的内存假节点，内置断连、超时、`unconfirmed` 与并发重放故障注入钩子及回归测试集。

### Gemini 轨（P2 视觉接力 Sidecar、手机锁屏推送与极客体验）
- [ ] **P2-Gemini-1 能力墙收编 `Glass` 外部视觉接管 Sidecar + 端到端加密手机 Web Push**：新增 `internal/gateway/sidecar_glass.go` 与 `web_push.go`，零内核耦合调用已安装的 `glass` 按需签发限时受限浏览器接管链接；宿主直发 VAPID + RFC 8291 端到端加密锁屏通知至手机 PWA，支持离线一键批复 `waiting_for_human` 或递交验证码。
- [ ] **P2-Gemini-2 白名单制 `/fwd/{port}/` 开发端口预览 + `magterm-setup` 自动布防技能**：新增 `internal/gateway/port_forward.go` 与 `skills/magterm-setup/SKILL.md`，对显式放行端口提供免公网暴露的 HTTP / WebSocket 浏览器秒级预览，并提供标准技能支持本地 AI 经 SSH 一键初始化新机器入网。

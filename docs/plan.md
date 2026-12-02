# Magterm 执行计划（Plan）

> **规则：做完一刀，删掉一刀。谁实现垂直链路，谁端到端负责该链路的单测、异常恢复与真实路径验收。**

## 双轨并行分工约定（按「垂直能力闭环」50 : 50 正交切分）

为避免“横切前后端导致互相等待接口、共享大文件冲突或底层责任悬空”，全计划按两条互不阻塞的**垂直业务闭环**并行推进，严禁顺手塞入 [roadmap.md](roadmap.md) 已明令排除的过度安全/合规包袱：

1. **独立工作树与提交规范**：
   - 两轨各自在独立工作树开发（`git worktree add ../magterm-gpt -b wave/gpt origin/main` 与 `git worktree add ../magterm-gemini -b wave/gemini origin/main`），仅暂存各自修改路径（`git add <paths>`）。
   - 每完成一个独立子项，必须跑通 `make check`、定点 `go test` 与真实调用路径验证，变基合入 `main` 后从本文件删去已完成项。
2. **两条垂直轨道与职责边界**：
   - **GPT 轨（连接与执行管道闭环）**：端到端负责「多路径直连抢跑与中继回退、执行副作用确定性标记（`effect`）与切路防重跑、局域网发现与公钥漫游、`/fwd/{port}/` 端口预览、管道故障注入回归与 OAuth 授权码落盘防重放」。
   - **Gemini 轨（桌面穿透与人机共驾闭环 · 已全部合入待交叉评审）**：端到端负责「`cua-driver` 全量解封与远端 Mac 透传（接入异步 `mcp_jobs` 与 `RequestID`）、落盘 `Pause / Stop` 急停与 5 秒键鼠礼让、`waiting_for_human` 跨重启可续接摇人状态机、手机端加密 Web Push、`Glass` 视觉接管 Sidecar 与 `magterm-setup` 内置技能」。
3. **两条正交基础约定（无交叉依赖，各自直接落地）**：
   - **生命周期与副作用确定性正交**：保留现有生命周期状态（`running / succeeded / failed / interrupted` 及新增 `waiting_for_human`）不变；错误与中断回执仅正交附带 `effect: "none" | "unknown"`（连接/启动前失败为 `none` 可安全重试；已发出但断连或超时未确认为 `unknown`，提示先查 `jobs` 或窗口状态）。
   - **`waiting_for_human` 恢复与并发语义**：挂起单持久化于 `mcp_jobs`（带 `expires_at` 过期时间，`RecoverMCPJobs` 启动时不将其误标为 `interrupted`）；人类应答采用单次 CAS 原子写入（桌面与手机同时点击仅首答生效，返回应答文本/确认结果供调用方通过既有 `jobs / io` 领取，不自动隐式重放高危动作）。

## 收口状态

双轨实现已合入，进入交叉审核。GPT 轨的首次配对、30 天滑动通行证、原生与脚本端点 mDNS、跨物理机 LAN/VPN 实际执行、关闭发现回退中继及端点重启后新端口重连均已验收。具体证据与边界见 [roadmap.md](roadmap.md)。

发版前仍需交叉审核；未将物理网卡重新配置、真实公网迁移或反方向受防火墙影响的临时端点连接记为已验收。

# Magterm 在线不停机升级设计文档

## 1. 目标与边界

- **极简零依赖**：仅使用 Go 标准库与现有 `purego`（不新增第三方模块），保持 `CGO_ENABLED=0` 单二进制约束。
- **体感不重启**：
  - 宿主 Agent（Gemini / Claude / Cursor 等）在 `ProtocolVersion` 与 `CatalogHash` 不变时**完全无需重启**；
  - 桌面控制台窗口（`Magterm.app --window`）与浏览器标签页**不关闭、不闪退**，后端版本号变更后原地静默刷新；
  - 后台 `magterm serve` 通过 **活跃任务排空 + `launchd` Socket Activation（端口托管）** 完成毫秒级换血，端口零 `ECONNREFUSED`。
- **安全可回滚**：下载后强制校验 `SHA256SUMS.txt`，冷启动 `--version` 预检通过才允许原子替换 `.app`，替换后健康检查失败自动回滚 `.bak`。
- **克制 UI 通知**：无更新时顶栏完全无痕；发现新版本后在右上角亮起胶囊按钮，提供更新日志确认、下载校验实时进度、活跃任务等待态与一键强制切换。

## 2. 架构与模块划分

1. **升级内核（`internal/update/update.go`）**
   - `CheckLatest`：请求 GitHub Releases `/repos/xuciro-commits/magterm/releases/latest`（带 `ETag` 缓存；API 限流时自动降级跟随 `/releases/latest` 302 跳转解析 tag）。
   - `Newer`：严格 SemVer 比较（支持 `v` 前缀与 prerelease）。
   - `SelectAsset`：macOS `.app` 形态匹配 `Magterm-macos-arm64.zip`，独立 CLI 形态匹配 `magterm-<os>-<arch>.tar.gz`。
   - `DownloadAndVerify`：流式下载（实时回报字节数与速率）→ `SHA256SUMS.txt` 强校验 → 防路径穿越解包 → 冷启动 `--version` 预检。
   - `SwapAtomic` / `Rollback`：同级目录 `.bak` 备份 + 原子 `rename` 替换，绝不原地覆盖正在运行的 Mach-O（规避 Apple Silicon 签名 `SIGKILL`）。

2. **网关状态机与 API（`internal/gateway/update.go`）**
   - 状态流转：`idle` → `checking` → `found` → `downloading` → `verifying` → `ready` → `waiting`（如有活跃任务/持久 PTY）→ `restarting` → 新版本就绪（或 `error`）。
   - 后台每 6 小时自动检查一次；支持手动触发。
   - 忙碌判定：直接查询 `Store.ActiveUpgradeBlockers()`（运行中 `jobs`、MCP RPC 与活跃持久 `PTY` 会话数）。有活跃任务且 `when != "now"` 时进入 `waiting`，任务清零并静默 `10s`（`idleSettle`）后自动切换。
   - 暴露 3 个管理员接口：
     - `GET /api/v1/update`：返回完整升级快照（当前/最新版本、状态、进度、速率、发布说明、活跃阻塞任务数、错误信息）。
     - `POST /api/v1/update/check`：立即检查远端最新版本。
     - `POST /api/v1/update/apply`：入参 `{"when":"idle"|"now"}`，执行下载、校验、原子替换并触发排空/切换。

3. **不停机切换与端口托管（`cmd/magterm/launchd_socket_darwin.go`、`cmd/magterm/service_darwin.go`、`cmd/magterm/main.go`）**
   - macOS 下通过 `purego` 调用 `libSystem.B.dylib` 的 `launch_activate_socket("Listeners", ...)`：
     - 当 LaunchAgent plist 声明 `Sockets.Listeners`（`127.0.0.1:18780`）时，`magterm serve` 直接接管 `launchd` 持有的监听套接字，换血期间内核持续接收新连接，零 `ECONNREFUSED`；
     - 未托管或独立 CLI 运行时自动无缝回退 `net.Listen("tcp", addr)`。
   - 切换回调：替换完成后向当前 `serve` 发送优雅退出信号（`SIGTERM` / `cancel`），待在途 HTTP 请求排空退出后由 `launchd` 立即拉起新版接管同一端口。

4. **前端右上角升级按钮与弹窗（`internal/gateway/web/index.html`、`style.css`、`app.js`）**
   - 位置：`.top-actions` 内（刷新按钮 `#refresh` 左侧），默认 `hidden`。
   - 交互：
     - `found`：亮起胶囊按钮 `更新 vX.Y.Z`，点击弹出更新说明确认框（显示版本对比、包体大小、Release Notes、“下载并升级 / 稍后”）；
     - `downloading / verifying`：按钮原位显示百分比、速率或阶段文案；
     - `waiting`：显示 `等待空闲升级`，悬停展示活跃任务数，再次点击可确认立即切换；
     - `restarting`：前端轮询 `/healthz` 直到 `version` 变化，原位无感刷新页面并弹出轻提示。

## 3. 实施步骤与验收标准

1. **阶段 1 — 升级内核 + 单测**：实现 `internal/update/` 及全套 mock HTTP / SHA256 / 压缩包 / 原子替换与回滚测试。
2. **阶段 2 — 网关状态机与 API + 单测**：实现 `internal/gateway/update.go` 与 `internal/gateway/update_test.go`，覆盖发现、下载、忙碌等待、强制立即切换与异常回退。
3. **阶段 3 — `launchd` Socket Activation 与 `serve` 接通**：实现 `cmd/magterm/launchd_socket_darwin.go`、`launchd_socket_other.go`，更新 `service_darwin.go` 与 `main.go`。
4. **阶段 4 — 前端右上角升级按钮与弹窗**：更新 `index.html`、`style.css`、`app.js`，并运行 `make check` 与 `go test ./...`。
5. **阶段 5 — 编译上线与实测闭环**：执行 `make upgrade` 原位上线新版 `Magterm.app`，通过 `magterm` MCP 实测调用 `/healthz`、`GET /api/v1/update`、`POST /api/v1/update/check` 验证线上状态与前端资产生效。

0.8.9 安全收口：发布必须具有 SHA256SUMS.txt；实际 macOS App 升级验证候选完整签名，若当前 App 为团队证书签名，则候选必须满足当前 designated requirement，拒绝签名降级造成 TCC 权限丢失。端口托管不等同于所有请求零延迟；真实换血需持续请求实测。

### 公开 Release 实测与界面修正

在隔离 launchd 服务中使用 GitHub 正式发布的 v0.8.8 App 与 v0.8.9 Release 资产进行真实在线升级。325 次新连接健康探测全部成功（P95 2 ms、最大 33 ms），111 次连续 MCP 调用成功，原 stdio 桥进程 PID 不变、五原语目录相同；运行中 Shell 任务完成后才切换。以上是单机单次实测，不是所有网络/负载场景的保证。

旧版 UI 实测按钮未触发升级请求：调用 api 时误用 fetch options 参数；快速换血时 UI 未观察到 restarting 且未重载。修正 POST JSON 调用、比较实际 current 版本与上次快照、轮询失败续试及同标签页重载。前端单独通过可控快照序列测试；不将它描述为旧版 UI 实测通过。公开包为 ad-hoc 签名，团队签名生产 App 必须使用匹配签名的制品，不为测试而降级用户权限。

更新发现：保留后台每 6 小时检查与 ETag 条件请求。管理员控制台登录/打开时自动检查一次；顶部「检查更新」始终提供独立入口，「刷新状态」同步发起检查。并发检查合并，活动升级不被检查重置，检查失败与安装失败分别显示。检查不下载、不安装。

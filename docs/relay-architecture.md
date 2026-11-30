# Magterm Relay · 主动接入 RFC

状态：联合评审候选，未实现。本文聚焦跨网主动接入、中继承载与安全生命周期；四层架构总纲见 [design.md](design.md)，执行接口与 K1–K10 见 [execution-contract.md](execution-contract.md)，实施顺序见 [roadmap.md](roadmap.md)。

## 1. 定位与边界

Relay 是 Unified Execution Fabric 中的**无状态公网帧交换承载**，不是独立产品、不是 VPN、也不是第二套执行引擎。现有 Local / SSH 保持免安装直连；Relay 仅用于让藏在企业防火墙、运营商 CGNAT 或对称型 NAT 后的设备，经所有者确认后主动出站接入 Controller。

- **优先覆盖**：Unix-like（macOS、Linux、OpenWrt/BusyBox、容器、边缘工控机）与 **Android 移动/工业终端**（验证期通过 Termux，产品化期通过极薄原生 Endpoint APK 扫码接入，无需 Termux）。Windows 后续单独评估。
- **不夸大承诺**：`443` 出站能覆盖绝大多数 NAT 与防火墙，但不承诺突破所有强审计企业代理；接入耗时、包体大小与内存占用以实测为准。

## 2. 零心智操作体验

### 场景 A：临时协助（默认 2 小时，用完即焚）
1. **发起方（AC）**：在「终端 → 邀请接入」填备注、选「临时协助」与允许的智能体范围，生成经可信渠道验证的一次性接入指令（或供 Android Endpoint APK 扫描的二维码）。
2. **被协助方（Endpoint）**：终端前台明确展示控制方身份、有效期、执行账户与退出方式，确认后才消费邀请并接入；不安装后台服务，不默认开启管理员权限。
3. **控制端呈现**：自动浮出标准 Terminal Card（标注 `临时协助 · 剩余时间`、`经中继延迟`、硬件与按需遥测、红色 `结束协助` 按钮），不展示 NAT/心跳等网络黑话。
4. **一键熔断**：对方按 `Ctrl+C`（Android 点通知栏「断开」）或控制端点「结束协助」，立即拒绝新任务、终止受控进程组、作废令牌并清理临时文件；任务审计保留在控制端。

### 场景 B：自有长期设备（含边缘机与工业 PDA）
显式确认信任 Controller 后作为常驻节点保留，支持断网自动重连与控制台单点管理；本地硬上限与撤销依然生效。不得将临时模式静默升级为后台常驻服务。

## 3. Android 与工业边缘端专项设计

- **无需 Termux 的产品化路径**：构建极薄的 **Magterm Endpoint Android APK**（内嵌 `CGO_ENABLED=0` `linux/arm64` Endpoint 二进制），使用 Android 原生 **Foreground Service** 保活（规避厂商后台杀进程，同时在前台通知栏常驻“已连接 / 点击断开”熔断开关）。
- **原生能力直通**：通过 Android 原生 API 将摄像头抓拍、定位、通知、电量、扫码广播暴露为标准原子命令，AI 试通后即可固化为 Skill/工具，避免在工业 PDA / 手机上开发和维护大量专用 App。
- **非 Root 沙箱天然安全**：未 Root 设备天然无法 `sudo`，直接满足最小权限与 K3/K8 约束。

## 4. 信任模型与端到端加密

- **Relay 零信任**：Relay 仅持有内存中的易失连接路由表，不能接触应用层明文、不保存私钥或管理员密码、不能签发授权或伪造对端身份；随时可替换或横向增减节点。
- **端到端加密（E2EE）**：外层 TLS 1.3 保护到 Relay；内层在 Controller 与 Endpoint 之间建立双向认证的端到端加密通道（优先评估标准 Go TLS 1.3 over relay stream，经专项安全评审后定稿，不自研未经审计的裸密码协议）。
- **一次性邀请与续租隔离**：邀请令牌短效且单次原子消费，秘密不放 URL 或日志；接入/重连凭据与邀请分离，重连不得延长所有者授权期限。

## 5. 协议与模块边界

| 边界 | 职责 |
| --- | --- |
| Controller ↔ Relay | 独立准入凭据、连接路由与流量/队列限额；Relay 不持有业务令牌 |
| Endpoint ↔ Relay | 受限路由注册与密文帧交换，禁止越权访问其他会话 |
| Controller ↔ Endpoint | 端到端认证、租约协商、Execution Contract 七操作、幂等与状态证据 |
| Endpoint ↔ OS / Android | 本地账户/沙箱边界、原生执行内核、前台保活与清理 |

源码保持清晰边界：`internal/relay`（中继与承载）不依赖 `gateway` 或 `Store`，`engine` 不增加无约束的 `workerRelay` 硬分支；小体积二进制/图片传输直接复用现有 4 MiB 多模态能力。

## 6. 决策共识与待定项

| 议题 | 当前共识 |
| --- | --- |
| 模块名称 | `Magterm Relay`；整体架构 `Unified Execution Fabric` |
| 平台优先级 | Unix-like（macOS/Linux/OpenWrt/容器）+ Android（Termux 验证 → 极薄 Endpoint APK）；Windows 延后 |
| 部署形态 | 单一自建 Relay 起步（如阿里云），拒绝万能密钥与中心化 SaaS 锁定 |
| 临时提权 | 首版禁止，且以真实 OS 约束为准（不仅关 UI 开关） |
| 分发入口 | 优先可信 Release 制品校验与显式确认（Android 支持二维码），不盲信中继下发未签名脚本 |
| 内层协议 | 标准 TLS 1.3 over stream 与成熟多路复用方案待 P4 专项评审定稿 |

# Magterm 待办计划（仅留未完成项）

> 当前基线：`v1.2.27+main`（2026-12-06）
> 维护铁律：**做完一刀，删掉一刀**。已完成事项、代码收口与 O01 / G4 / SPKI 实证结论均已合入主线或归入发布记录，本文档仅保留尚需物理宿主重启或真机人工签收的收尾项。

## 残余真机与生产环境签收（零内核欠账）

### 1. 日常生产库首批沉淀资产主人签注与工作区对齐

- **已完成实证**：隔离 `v1.2.27` 守护进程已跑通「准入立项 → `precipitated_assets` 入库与主人核验 → 全新零剧透会话 `nodes(action="search")` 一步命中执行 → `capability-mine --since-ms` 准确回填 `observed_use` / `zombie_zero_hit`」全闭环。
- **剩余动作**：本机生产守护进程（`127.0.0.1:18780`）中已登记的 `verified-transfer`、`repo-ci-snapshot`、`safe-patch` 当前位于 `magterm` 工作区且处于 `registered_unverified` 试用态，而日常客户端令牌绑定在 `home` 工作区；待主人完成核验签注（`owner_verified`）并对齐目标工作区作用域后即可在日常会话默认生效。

### 2. 系统自启动物理重启拉起与双端移动真机手感签收

- **已完成实证**：Linux `curl 8.14.1 (OpenSSL/3.5.4)` 已实测通过短码 Ed25519 TLS 1.3 `--pinnedpubkey sha256//...` 正向下载与错误公钥拦截（`exit=90`）；Android 锁屏推送通知唤醒已由主人真机确认。
- **剩余动作**：
  1. 在干净 macOS（`launchd`）与 Linux（`systemd`）节点完成正向自启动注册后，执行一次真实物理重启/重登，确认守护进程自动拉起、连接自愈且无孤儿进程。
  2. 在物理 iPhone（Safari / 主屏幕 PWA）与 Android 真机上完成单屏深色工牌日常手感（陀螺仪倾角、三栏切换、`HumanGate` 审批）及 Wi-Fi / 蜂窝切网重连最终签收。
